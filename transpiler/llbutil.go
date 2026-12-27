package transpiler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/containerd/platforms"
	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/client/llb/sourceresolver"
	"github.com/nektos/act/pkg/exprparser"
	"github.com/nektos/act/pkg/model"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"gopkg.in/yaml.v3"
)

type modelOutput = model.Output
type modelWorkflowCallOutput = model.WorkflowCallOutput

func normalizeOptions(opts *Options) {
	if opts.DefaultImage == "" {
		opts.DefaultImage = DefaultRunnerImage
	}
	if opts.WorkspaceDir == "" {
		opts.WorkspaceDir = DefaultWorkspaceDir
	}
	if opts.RunnerImageMap == nil {
		opts.RunnerImageMap = DefaultRunnerImages()
	}
	if opts.Event == "" {
		opts.Event = "push"
	}
}

func parseRunnerPlatform(platform string) (osName, archName string) {
	osName = "Linux"
	archName = "X64"
	if platform == "" {
		return osName, archName
	}
	parts := strings.Split(strings.ToLower(strings.TrimSpace(platform)), "/")
	if len(parts) >= 1 {
		switch parts[0] {
		case "linux":
			osName = "Linux"
		case "darwin":
			osName = "macOS"
		case "windows":
			osName = "Windows"
		}
	}
	if len(parts) >= 2 {
		switch parts[1] {
		case "arm64", "aarch64":
			archName = "ARM64"
		case "arm":
			archName = "ARM"
		case "amd64", "x86_64":
			archName = "X64"
		case "386":
			archName = "X86"
		default:
			archName = strings.ToUpper(parts[1])
		}
	}
	return osName, archName
}

func withMetaOpts(opts Options, customName string) []llb.ImageOption {
	imgOpts := []llb.ImageOption{llb.WithCustomName(customName)}
	if opts.MetaResolver != nil {
		imgOpts = append(imgOpts, llb.WithMetaResolver(opts.MetaResolver))
	}
	if opts.ResolveDigest {
		imgOpts = append(imgOpts, llb.ResolveDigest(true))
	}
	if opts.Platform != "" {
		if p, err := platforms.Parse(opts.Platform); err == nil {
			imgOpts = append(imgOpts, llb.Platform(p))
		}
	}
	return imgOpts
}

func makeHashFilesFunc(ctx context.Context, readFile ReadFileFunc) func([]reflect.Value) (any, error) {
	return func(args []reflect.Value) (any, error) {
		if readFile == nil || len(args) == 0 {
			return "", nil
		}
		h := sha256.New()
		matched := false
		for _, a := range args {
			pattern := strings.TrimSpace(fmt.Sprint(a.Interface()))
			if pattern == "" || strings.HasPrefix(pattern, "!") {
				continue
			}
			dt, err := readFile(ctx, pattern)
			if err != nil {
				continue
			}
			sum := sha256.Sum256(dt)
			h.Write(sum[:])
			matched = true
		}
		if !matched {
			return "", nil
		}
		return hex.EncodeToString(h.Sum(nil)), nil
	}
}

func buildGitHubContext(jobID string, opts Options) *model.GithubContext {
	if opts.GitHubContext == nil {
		return &model.GithubContext{
			EventName: opts.Event,
			Workspace: opts.WorkspaceDir,
			Job:       jobID,
		}
	}
	cp := *opts.GitHubContext
	cp.Job = jobID
	if cp.EventName == "" {
		cp.EventName = opts.Event
	}
	if cp.Workspace == "" {
		cp.Workspace = opts.WorkspaceDir
	}
	return &cp
}

func collectWorkflowInputs(wf *model.Workflow, overrides map[string]string) map[string]string {
	out := make(map[string]string, len(overrides))
	if wd := wf.WorkflowDispatchConfig(); wd != nil {
		for k, v := range wd.Inputs {
			if v.Default != "" {
				out[k] = v.Default
			}
		}
	}
	if wc := wf.WorkflowCallConfig(); wc != nil {
		for k, v := range wc.Inputs {
			if v.Default.Kind == yaml.ScalarNode && v.Default.Value != "" {
				out[k] = v.Default.Value
			}
		}
	}
	for k, v := range overrides {
		out[k] = v
	}
	return out
}

func sortedJobIDs(wf *model.Workflow) []string {
	ids := wf.GetJobIDs()
	sort.Strings(ids)
	return ids
}

func mergeMaps(maps ...map[string]string) map[string]string {
	out := make(map[string]string)
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

func safeJobEnv(j *model.Job) map[string]string {
	var env map[string]string
	_ = withDecodeGuard(func() error {
		env = j.Environment()
		return nil
	})
	return env
}

func safeStepEnv(s *model.Step) map[string]string {
	var env map[string]string
	_ = withDecodeGuard(func() error {
		env = s.Environment()
		return nil
	})
	return env
}

func safeStepGetEnv(s *model.Step) map[string]string {
	var env map[string]string
	_ = withDecodeGuard(func() error {
		env = s.GetEnv()
		return nil
	})
	return env
}

func appendSortedEnv(runOpts []llb.RunOption, env map[string]string) []llb.RunOption {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		runOpts = append(runOpts, llb.AddEnv(k, env[k]))
	}
	return runOpts
}

func appendCacheMounts(runOpts []llb.RunOption, caches []CacheMountSpec) []llb.RunOption {
	for _, cm := range caches {
		runOpts = append(runOpts, llb.AddMount(
			cm.Path,
			llb.Scratch(),
			llb.AsPersistentCacheDir(cm.ID, llb.CacheMountShared),
		))
	}
	return runOpts
}

func appendDepMounts(runOpts []llb.RunOption, depStates map[string]llb.State, filter []string) []llb.RunOption {
	if len(depStates) == 0 {
		return runOpts
	}
	ids := filter
	if ids == nil {
		ids = make([]string, 0, len(depStates))
		for k := range depStates {
			ids = append(ids, k)
		}
		sort.Strings(ids)
	}
	for _, depID := range ids {
		if ds, ok := depStates[depID]; ok {
			runOpts = append(runOpts, llb.AddMount(
				fmt.Sprintf("/.draxel/needs/%s", sanitizePathSegment(depID)),
				ds,
				llb.Readonly,
			))
		}
	}
	return runOpts
}

func appendSSH(runOpts []llb.RunOption, sshIDs []string) []llb.RunOption {
	for _, sshID := range sshIDs {
		runOpts = append(runOpts, llb.AddSSHSocket(llb.SSHID(sshID), llb.SSHOptional))
	}
	return runOpts
}

func appendSecrets(runOpts []llb.RunOption, directIDs []string, bindings map[string]string, required []string) []llb.RunOption {
	add := func(secretID, envName string) {
		secOpts := []llb.SecretOption{
			llb.SecretID(secretID),
			llb.SecretAsEnvName(envName),
		}
		if !containsString(required, secretID) {
			secOpts = append(secOpts, llb.SecretOptional)
		}
		runOpts = append(runOpts, llb.AddSecret(fmt.Sprintf("/run/secrets/%s", envName), secOpts...))
	}
	for _, secretID := range directIDs {
		add(secretID, secretID)
	}
	var bindingKeys []string
	for k := range bindings {
		bindingKeys = append(bindingKeys, k)
	}
	sort.Strings(bindingKeys)
	for _, envName := range bindingKeys {
		add(bindings[envName], envName)
	}
	return runOpts
}

func setupActionCacheMounts(jobID, uses string) []CacheMountSpec {
	switch {
	case strings.HasPrefix(uses, "actions/setup-go"):
		return []CacheMountSpec{
			{ID: sanitizeCacheID(jobID, "setup-go", "/go/pkg/mod"), Path: "/go/pkg/mod"},
			{ID: sanitizeCacheID(jobID, "setup-go", "/root/.cache/go-build"), Path: "/root/.cache/go-build"},
		}
	case strings.HasPrefix(uses, "actions/setup-node"):
		return []CacheMountSpec{
			{ID: sanitizeCacheID(jobID, "setup-node", "/root/.npm"), Path: "/root/.npm"},
		}
	case strings.HasPrefix(uses, "actions/setup-python"):
		return []CacheMountSpec{
			{ID: sanitizeCacheID(jobID, "setup-python", "/root/.cache/pip"), Path: "/root/.cache/pip"},
		}
	default:
		return nil
	}
}

func evalContinueOnError(interp exprparser.Interpreter, raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	if b, err := strconv.ParseBool(raw); err == nil {
		return b
	}
	return evalBool(interp, raw)
}

func evalBool(interp exprparser.Interpreter, expr string) bool {
	res, err := interp.Evaluate(expr, exprparser.DefaultStatusCheckSuccess)
	if err != nil {
		return true
	}
	if b, ok := res.(bool); ok {
		return b
	}
	return true
}

// resolveJobImage interpolates container.image and runs-on labels BEFORE
// looking them up in opts.RunnerImageMap (Phase 1 Bug 1 fix).
func resolveJobImage(job *model.Job, interp exprparser.Interpreter, opts Options) string {
	if c := job.Container(); c != nil && c.Image != "" {
		return interpolateString(interp, c.Image)
	}
	for _, rawLabel := range job.RunsOn() {
		label := interpolateString(interp, rawLabel)
		if img, ok := opts.RunnerImageMap[label]; ok {
			return img
		}
	}
	return opts.DefaultImage
}

func resolveOCIImageConfig(ctx context.Context, mr llb.ImageMetaResolver, ref string) *ocispecs.Image {
	if mr == nil || ref == "" {
		return nil
	}
	_, _, dt, err := mr.ResolveImageConfig(ctx, ref, sourceresolver.Opt{})
	if err != nil || len(dt) == 0 {
		return nil
	}
	var img ocispecs.Image
	if err := json.Unmarshal(dt, &img); err != nil {
		return nil
	}
	return &img
}

func collectSecrets(script string, stepEnv, jobEnv map[string]string, extra []string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, id := range extra {
		add(id)
	}
	for _, id := range extractSecretRefs(script) {
		add(id)
	}
	for _, v := range stepEnv {
		for _, id := range extractSecretRefs(v) {
			add(id)
		}
	}
	for _, v := range jobEnv {
		for _, id := range extractSecretRefs(v) {
			add(id)
		}
	}
	sort.Strings(out)
	return out
}

func extractSecretRefs(s string) []string {
	matches := secretRefPattern.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, m[1])
	}
	return out
}

func rewriteSecretRefsForShell(s string) string {
	return secretRefPattern.ReplaceAllString(s, `${$1}`)
}

func isCacheAction(uses string) bool {
	return strings.HasPrefix(uses, "actions/cache")
}

func sanitizeCacheID(jobID, key, target string) string {
	sum := sha256.Sum256([]byte(jobID + ":" + key + ":" + target))
	return "draxel-" + hex.EncodeToString(sum[:8])
}

func containsString(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

func toAnyMap(in map[string]string) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func interpolateString(interp exprparser.Interpreter, s string) string {
	if interp == nil || !strings.Contains(s, "${{") {
		return s
	}
	return exprRefPattern.ReplaceAllStringFunc(s, func(match string) string {
		if secretRefPattern.MatchString(match) ||
			stepOutputRefPattern.MatchString(match) ||
			stepOutcomePattern.MatchString(match) ||
			stepConclusionPattern.MatchString(match) ||
			needsOutputPattern.MatchString(match) {
			return match
		}
		res, err := interp.Evaluate(match, exprparser.DefaultStatusCheckNone)
		if err != nil || res == nil {
			return match
		}
		return fmt.Sprint(res)
	})
}
