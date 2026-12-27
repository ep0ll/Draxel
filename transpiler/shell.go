package transpiler

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/moby/buildkit/client/llb"
)

var (
	secretRefPattern      = regexp.MustCompile(`\$\{\{\s*secrets\.([A-Za-z0-9_]+)\s*\}\}`)
	stepOutputRefPattern  = regexp.MustCompile(`\$\{\{\s*steps\.([A-Za-z0-9_-]+)\.outputs\.([A-Za-z0-9_-]+)\s*\}\}`)
	stepOutcomePattern    = regexp.MustCompile(`\$\{\{\s*steps\.([A-Za-z0-9_-]+)\.outcome\s*\}\}`)
	stepConclusionPattern = regexp.MustCompile(`\$\{\{\s*steps\.([A-Za-z0-9_-]+)\.conclusion\s*\}\}`)
	needsOutputPattern    = regexp.MustCompile(`\$\{\{\s*needs\.([A-Za-z0-9_-]+)\.outputs\.([A-Za-z0-9_-]+)\s*\}\}`)
	jobsOutputPattern     = regexp.MustCompile(`\$\{\{\s*jobs\.([A-Za-z0-9_-]+)\.outputs\.([A-Za-z0-9_-]+)\s*\}\}`)
	exprRefPattern        = regexp.MustCompile(`\$\{\{\s*(.*?)\s*\}\}`)
)

// githubEnvHelpers provides pure-POSIX parsers for GITHUB_ENV and GITHUB_OUTPUT
// supporting both single-line `KEY=VALUE` (including unquoted spaces) and
// GitHub Actions' multiline heredoc `KEY<<DELIMITER ... DELIMITER` format.
const githubEnvHelpers = `touch /tmp/github_env /tmp/github_path /tmp/github_output /tmp/github_state /tmp/github_step_summary
__draxel_kv() {
  _f="$1"; _k="$2"
  [ -f "$_f" ] || return 0
  awk -v key="$_k" '
    delim != "" {
      if ($0 == delim) { delim = ""; last = val; val = "" }
      else { val = (val == "" ? $0 : val "\n" $0) }
      next
    }
    index($0, key "<<") == 1 {
      delim = substr($0, length(key) + 3); val = ""; next
    }
    index($0, key "=") == 1 {
      last = substr($0, length(key) + 2)
    }
    END { printf "%s", last }
  ' "$_f"
}
__draxel_load_env() {
  _f="$1"
  [ -s "$_f" ] || return 0
  _delim=""; _key=""; _val=""
  while IFS= read -r _line || [ -n "$_line" ]; do
    if [ -n "$_delim" ]; then
      if [ "$_line" = "$_delim" ]; then
        export "$_key=$_val"
        _delim=""; _key=""; _val=""
      else
        if [ -z "$_val" ]; then _val="$_line"; else _val="$_val
$_line"; fi
      fi
      continue
    fi
    case "$_line" in
      *"<<"*)
        _key="${_line%%<<*}"
        _delim="${_line#*<<}"
        _val=""
        ;;
      *=*)
        _key="${_line%%=*}"
        _val="${_line#*=}"
        export "$_key=$_val"
        ;;
    esac
  done < "$_f"
}
__draxel_load_env /tmp/github_env
if [ -s /tmp/github_path ]; then
  PATH="$(tr '\n' ':' < /tmp/github_path)$PATH"
  export PATH
fi
`

func wrapWithGitHubEnv(cmd string) string {
	return githubEnvHelpers + cmd
}

func wrapWithStepOutcome(stepID, cmd string, continueOnErr bool) string {
	seg := sanitizePathSegment(stepID)
	if continueOnErr {
		return fmt.Sprintf(`mkdir -p /tmp/draxel_steps/%s
if (
%s
); then
  echo success > /tmp/draxel_steps/%s/outcome
  echo success > /tmp/draxel_steps/%s/conclusion
else
  echo failure > /tmp/draxel_steps/%s/outcome
  echo success > /tmp/draxel_steps/%s/conclusion
fi
if [ -f /tmp/github_output ]; then cp /tmp/github_output /tmp/draxel_steps/%s/outputs; fi`, seg, cmd, seg, seg, seg, seg, seg)
	}
	return fmt.Sprintf(`mkdir -p /tmp/draxel_steps/%s
%s
echo success > /tmp/draxel_steps/%s/outcome
echo success > /tmp/draxel_steps/%s/conclusion
if [ -f /tmp/github_output ]; then cp /tmp/github_output /tmp/draxel_steps/%s/outputs; fi`, seg, cmd, seg, seg, seg)
}

func shellArgs(shell, cmd string) []string {
	switch strings.ToLower(strings.TrimSpace(shell)) {
	case "bash":
		return []string{"/bin/bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", cmd}
	case "python", "python3":
		return []string{"python3", "-c", cmd}
	case "pwsh":
		return []string{"pwsh", "-Command", cmd}
	case "powershell":
		return []string{"powershell", "-Command", cmd}
	case "sh", "":
		return []string{"/bin/sh", "-e", "-c", cmd}
	default:
		if strings.Contains(shell, "{0}") {
			parts := strings.Fields(strings.ReplaceAll(shell, "{0}", ""))
			if len(parts) > 0 {
				return append(parts, "-c", cmd)
			}
		}
		return []string{"/bin/sh", "-e", "-c", cmd}
	}
}

// buildShellCmdString quotes shellArgs(shell, cmd) as a POSIX command string
// so timeout-minutes preserves the exact configured shell (bash, python, etc.).
func buildShellCmdString(shell, cmd string) string {
	args := shellArgs(shell, cmd)
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}

func buildTimeoutArgs(shell, cmd string, mins int) []string {
	inner := buildShellCmdString(shell, cmd)
	return []string{"/bin/sh", "-e", "-c", fmt.Sprintf("if command -v timeout >/dev/null 2>&1; then timeout %dm %s; else %s; fi", mins, inner, inner)}
}

func parseTimeoutMinutes(raw string) (int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func emitJobOutputs(jobID string, outputs map[string]string, st llb.State, workDir string) llb.State {
	var keys []string
	for k := range outputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(githubEnvHelpers)
	for _, k := range keys {
		fmt.Fprintf(&b, "printf '%%s=%%s\\n' %q \"%s\" >> /tmp/github_output\n", k, rewriteRuntimeRefsForShell(outputs[k]))
	}
	return st.Run(
		llb.Args([]string{"/bin/sh", "-e", "-c", b.String()}),
		llb.Dir(workDir),
		llb.WithCustomName(fmt.Sprintf("[%s] export job outputs", jobID)),
	).Root()
}

func emitWorkflowCallOutputs(jobID string, outputs map[string]modelWorkflowCallOutput, st llb.State, workDir string) llb.State {
	var keys []string
	for k := range outputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(githubEnvHelpers)
	for _, k := range keys {
		val := jobsOutputPattern.ReplaceAllStringFunc(outputs[k].Value, func(m string) string {
			sub := jobsOutputPattern.FindStringSubmatch(m)
			seg := sanitizePathSegment(sub[1])
			return fmt.Sprintf("$(if [ -f /draxel-out/%s/github_output ]; then __draxel_kv /draxel-out/%s/github_output %s; else __draxel_kv /tmp/github_output %s; fi)", seg, seg, sub[2], sub[2])
		})
		fmt.Fprintf(&b, "printf '%%s=%%s\\n' %q \"%s\" >> /tmp/github_output\n", k, val)
	}
	return st.Run(
		llb.Args([]string{"/bin/sh", "-e", "-c", b.String()}),
		llb.Dir(workDir),
		llb.WithCustomName(fmt.Sprintf("[%s] export workflow_call outputs", jobID)),
	).Root()
}

func emitCompositeOutputs(jobID, stepID string, outputs map[string]modelOutput, st llb.State, workDir string) llb.State {
	seg := sanitizePathSegment(stepID)
	var keys []string
	for k := range outputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(githubEnvHelpers)
	fmt.Fprintf(&b, "mkdir -p '/tmp/draxel_steps/%s'\n", seg)
	for _, k := range keys {
		fmt.Fprintf(&b, "printf '%%s=%%s\\n' %q \"%s\" >> '/tmp/draxel_steps/%s/outputs'\n", k, rewriteRuntimeRefsForShell(outputs[k].Value), seg)
	}
	return st.Run(
		llb.Args([]string{"/bin/sh", "-e", "-c", b.String()}),
		llb.Dir(workDir),
		llb.WithCustomName(fmt.Sprintf("[%s] export %s outputs", jobID, stepID)),
	).Root()
}

func buildUploadArtifactScript(artName, rawPath, workDir, ifNoFiles string) string {
	seg := sanitizePathSegment(artName)
	var b strings.Builder
	fmt.Fprintf(&b, "DEST='/tmp/draxel_artifacts/%s'\nrm -rf \"$DEST\" && mkdir -p \"$DEST\"\n_found=0\n", seg)
	for _, p := range strings.Split(rawPath, "\n") {
		if p = strings.TrimSpace(p); p != "" {
			full := resolvePath(workDir, p)
			if strings.ContainsAny(full, "*?[") {
				fmt.Fprintf(&b, "for _m in %s; do if [ -e \"$_m\" ]; then cp -a \"$_m\" \"$DEST/\"; _found=1; fi; done\n", full)
			} else {
				fmt.Fprintf(&b, "if [ -e %q ]; then cp -a %q \"$DEST/\"; _found=1; fi\n", full, full)
			}
		}
	}
	switch ifNoFiles {
	case "error":
		fmt.Fprintf(&b, "if [ \"$_found\" -eq 0 ]; then echo 'draxel: no files found for artifact %s' >&2; exit 1; fi\n", artName)
	case "warn":
		fmt.Fprintf(&b, "if [ \"$_found\" -eq 0 ]; then echo '::warning::no files found for artifact %s'; fi\n", artName)
	}
	return b.String()
}

func buildDownloadArtifactScript(artName, pattern string, mergeMultiple bool, destDir string, depStates map[string]llb.State) string {
	depIDs := make([]string, 0, len(depStates))
	for k := range depStates {
		depIDs = append(depIDs, k)
	}
	sort.Strings(depIDs)
	var b strings.Builder
	fmt.Fprintf(&b, "mkdir -p %q\n", destDir)
	for _, depID := range depIDs {
		seg := sanitizePathSegment(depID)
		switch {
		case artName != "":
			aseg := sanitizePathSegment(artName)
			fmt.Fprintf(&b, "if [ -d '/.draxel/needs/%s/tmp/draxel_artifacts/%s' ]; then cp -a '/.draxel/needs/%s/tmp/draxel_artifacts/%s/.' %q/; fi\n", seg, aseg, seg, aseg, destDir)
		case pattern != "":
			fmt.Fprintf(&b, "for _d in /.draxel/needs/%s/tmp/draxel_artifacts/%s; do [ -d \"$_d\" ] || continue; _n=\"$(basename \"$_d\")\"; if [ %v = true ]; then cp -a \"$_d/.\" %q/; else mkdir -p %q/\"$_n\" && cp -a \"$_d/.\" %q/\"$_n\"/; fi; done\n", seg, pattern, mergeMultiple, destDir, destDir, destDir)
		default:
			fmt.Fprintf(&b, "if [ -d '/.draxel/needs/%s/tmp/draxel_artifacts' ]; then cp -a '/.draxel/needs/%s/tmp/draxel_artifacts/.' %q/; fi\n", seg, seg, destDir)
		}
	}
	return b.String()
}

func hasRuntimeRef(s string) bool {
	return stepOutputRefPattern.MatchString(s) ||
		stepOutcomePattern.MatchString(s) ||
		stepConclusionPattern.MatchString(s) ||
		needsOutputPattern.MatchString(s) ||
		strings.Contains(s, "steps.") && (strings.Contains(s, ".outputs.") || strings.Contains(s, ".outcome") || strings.Contains(s, ".conclusion"))
}

// buildRuntimeIfGuard converts common step `if:` expressions referencing
// dynamic step/needs runtime values into a POSIX test expression.
func buildRuntimeIfGuard(rawIf string) string {
	expr := strings.TrimSpace(rawIf)
	expr = strings.TrimPrefix(expr, "${{")
	expr = strings.TrimSuffix(expr, "}}")
	expr = strings.TrimSpace(expr)

	// Normalize simple `==` / `!=` comparisons containing steps.* or needs.*.
	op := ""
	var parts []string
	if strings.Contains(expr, "==") {
		op = "="
		parts = strings.SplitN(expr, "==", 2)
	} else if strings.Contains(expr, "!=") {
		op = "!="
		parts = strings.SplitN(expr, "!=", 2)
	}
	if op != "" && len(parts) == 2 {
		lhs := rewriteBareRuntimeRef(strings.TrimSpace(parts[0]))
		rhs := strings.Trim(strings.TrimSpace(parts[1]), "'\"")
		return fmt.Sprintf("[ \"%s\" %s \"%s\" ]", lhs, op, rhs)
	}
	// Bare expression: run if non-empty.
	return fmt.Sprintf("[ -n \"%s\" ]", rewriteBareRuntimeRef(expr))
}

func rewriteBareRuntimeRef(s string) string {
	if !strings.Contains(s, "${{") {
		return rewriteRuntimeRefsForShell("${{ " + s + " }}")
	}
	return rewriteRuntimeRefsForShell(s)
}

func rewriteRuntimeRefsForShell(s string) string {
	s = stepOutputRefPattern.ReplaceAllStringFunc(s, func(m string) string {
		sub := stepOutputRefPattern.FindStringSubmatch(m)
		return fmt.Sprintf("$(__draxel_kv /tmp/draxel_steps/%s/outputs %s)", sanitizePathSegment(sub[1]), sub[2])
	})
	s = stepOutcomePattern.ReplaceAllStringFunc(s, func(m string) string {
		sub := stepOutcomePattern.FindStringSubmatch(m)
		return fmt.Sprintf("$(cat /tmp/draxel_steps/%s/outcome 2>/dev/null || echo skipped)", sanitizePathSegment(sub[1]))
	})
	s = stepConclusionPattern.ReplaceAllStringFunc(s, func(m string) string {
		sub := stepConclusionPattern.FindStringSubmatch(m)
		return fmt.Sprintf("$(cat /tmp/draxel_steps/%s/conclusion 2>/dev/null || echo skipped)", sanitizePathSegment(sub[1]))
	})
	s = needsOutputPattern.ReplaceAllStringFunc(s, func(m string) string {
		sub := needsOutputPattern.FindStringSubmatch(m)
		return fmt.Sprintf("$(__draxel_kv /.draxel/needs/%s/tmp/github_output %s)", sanitizePathSegment(sub[1]), sub[2])
	})
	return s
}

func extractNeedsOutputJobs(script string, stepEnv, stepWith map[string]string, stepIf string) []string {
	seen := make(map[string]bool)
	var out []string
	scan := func(s string) {
		for _, m := range needsOutputPattern.FindAllStringSubmatch(s, -1) {
			if !seen[m[1]] {
				seen[m[1]] = true
				out = append(out, m[1])
			}
		}
	}
	scan(script)
	scan(stepIf)
	for _, v := range stepEnv {
		scan(v)
	}
	for _, v := range stepWith {
		scan(v)
	}
	sort.Strings(out)
	return out
}

func resolvePath(base, p string) string {
	if p == "" {
		return base
	}
	if path.IsAbs(p) {
		return p
	}
	return path.Join(base, strings.TrimPrefix(p, "./"))
}

func sanitizePathSegment(s string) string {
	return strings.NewReplacer("/", "_", "[", "_", "]", "_", ":", "_", " ", "_").Replace(s)
}
