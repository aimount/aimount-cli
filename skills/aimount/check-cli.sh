#!/bin/sh
# Offline: some older versions return success and parent help for unknown commands.
set -eu
aimount --version --json
check() {
  flag=$1
  shift
  help=$(aimount "$@" --help)
  case "$help" in
    *"  aimount $* "*"$flag"*) return ;;
  esac
  printf 'Incompatible aimount: need %s %s. Use the Environment CLI shipped with this Skill.\n' "$*" "$flag" >&2
  exit 1
}
check --env status
check --allow-key-destination-change apply
check --recover-key agent test
check --rates model sample
check --from-env model probe
check --prefix storage sync
check --json operation status
