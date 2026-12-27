console.log('toolkit-post: STATE_pre_token=' + (process.env.STATE_pre_token || 'missing'));
if (process.env.STATE_pre_token !== 'draxel-pre-state-ok') {
  process.exit(1);
}
