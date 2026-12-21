#!/usr/bin/env bash
# Flow runs this once per version of this script, on retry and after a sandbox rebuild. Git does not clone
# hooks: without this a session's push has no gate, and Flow refuses the merge.
set -euo pipefail

# Not `ship hooks`: that hook runs master's ship, ship gates itself with the branch's own.
marker="Written by ship's .flow/setup.sh"
hook="$(git rev-parse --path-format=absolute --git-path hooks/pre-push)"
common="$(git rev-parse --path-format=absolute --git-common-dir)"

# core.hooksPath elsewhere: a shared dir would gate other repos, one in the work tree goes with Flow's temporary
# setup worktree. `ship hooks` refuses both too.
case "$hook" in
  "$common"/*) ;;
  *)
    echo "pre-push hook path $hook is outside $common (core.hooksPath): unset it for this clone" >&2
    exit 1
    ;;
esac

# Ours is rewritten, and so is the one `ship hooks` installs; any other is someone's own.
if [ -L "$hook" ] || { [ -e "$hook" ] && ! grep -qF -e "$marker" -e "Installed by ship hooks" "$hook"; }; then
  echo "$hook exists and is not ship's: merge it by hand" >&2
  exit 1
fi

# Renamed over, never written in place: sh reads a running hook as it goes.
mkdir -p "$(dirname "$hook")"
tmp="$(mktemp "$hook.XXXXXX")"
trap 'rm -f "$tmp"' EXIT
cat > "$tmp" <<EOF
#!/bin/sh
# $marker. Gates the push with the branch's own ship.
EOF
# Deletes and tags pass before go builds ship, as in the hook `ship hooks` installs (internal/hook).
cat >> "$tmp" <<'HOOK'
refs="$(cat)"
gate=0
while read -r local_ref local_sha remote_ref _; do
	[ -z "$local_ref" ] && continue
	case "$local_sha" in *[!0]*) ;; *) continue ;; esac # a delete: all zeros, 40 (SHA-1) or 64 (SHA-256)
	case "$remote_ref" in refs/tags/*) continue ;; esac # what is updated decides, not the local name
	gate=1
done <<EOF
$refs
EOF
[ "$gate" = 1 ] || exit 0
printf '%s\n' "$refs" | go run . pre-push "$@"
HOOK
chmod 755 "$tmp"
mv "$tmp" "$hook"
