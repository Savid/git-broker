#!/bin/sh
# Prints each new approval request as it arrives. After a break it carries on
# from the last event it saw, so it misses none, but it does not show what was
# waiting before it started. It needs curl, jq and a login with the events right
# in a curl config file:
#
#   header = "Authorization: Bearer gbm_…"
#
# Usage: print-approvals.sh [URL] [CURL_CONFIG]
url=${1:-http://localhost:8081}
config=${2:-$HOME/.curlrc}
seen=$(mktemp)
trap 'rm -f "$seen"' EXIT
trap exit INT TERM

while true; do
	last=$(cat "$seen")
	curl -q -K "$config" -sS --fail --no-buffer ${last:+-H "Last-Event-ID: $last"} \
		"$url/api/v1/events/stream?type=approval.requested" |
		while IFS= read -r line; do
			case $line in
			'id: '*) echo "${line#id: }" > "$seen" ;;
			'data: '*'"approval.requested"'*)
				printf '%s\n' "${line#data: }" |
					jq -r '"\(.approval)  \(.account) wants to \(.needs | map("\(.action) \(.detail // .ref // "") in \(.repo // "its session")") | join(" and "))"'
				;;
			esac
		done
	sleep 2
done
