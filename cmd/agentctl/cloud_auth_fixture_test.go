package main

// cloudAuthStatusScript answers the cloud login probes a fake launcher sees
// before a real claude-cloud or codex-cloud launch: signed in by default. Each
// probe appends a line to "<script>.probes"; a "<script>.auth" file, when
// present, is sourced first so a test can print another status and exit.
const cloudAuthStatusScript = `if [ "$1 $2 $3" = "auth status --json" ]; then echo auth >> "$0.probes"; if [ -f "$0.auth" ]; then . "$0.auth"; fi; echo '{"loggedIn":true,"authMethod":"claude.ai"}'; exit 0; fi
if [ "$1 $2" = "login status" ]; then echo auth >> "$0.probes"; if [ -f "$0.auth" ]; then . "$0.auth"; fi; echo 'Logged in using ChatGPT' >&2; exit 0; fi
`
