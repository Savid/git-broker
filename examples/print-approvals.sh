#!/bin/sh
# Prints each new approval request as it arrives. After a break it carries on
# from the last event it saw, and says so if git-broker has removed some since.
# It does not show what was waiting before it started. It needs curl, jq and a
# login with the events right in a curl config file:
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
			'id: '*) id=${line#id: } data= ;;
			'data: '*) data=${line#data: } ;;
			'') # the event is whole, so it counts as seen once it is printed
				[ -n "$data" ] && printf '%s\n' "$data" |
					jq -r 'if .type == "stream.missed" then "Some requests may be missing: \(.reason)" else empty end,
						(select(.type == "approval.requested") | "\(.approval)  \(.session) wants to \(.needs | map("\(.action) \(.detail // .ref // "") in \(.repo // "its session")") | join(" and "))\(if .needsOmitted then " and \(.needsOmitted) more: look at the approval" else "" end)\(if .reason then ", \(.reason)" else "" end)")' &&
					echo "$id" > "$seen"
				data=
				;;
			esac
		done
	sleep 2
done
