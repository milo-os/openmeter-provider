#!/bin/bash
# On pay as you go nothing is billed up front, so a Preview has no one-time
# or recurring charges to show.
. ./lib.sh

request e2e-ir-preview-next Preview >/dev/null
st=$(wait_done e2e-ir-preview-next)

ok=$(echo "$st" | jq -r '.phase == "Succeeded" and ((.lines // []) | length) == 0 and (.total | tonumber) == 0')
[ "$ok" = "true" ] || fail "unexpected preview on pay as you go" "$st"
echo "OK: $(echo "$st" | jq -r '.conditions[] | select(.type == "Completed") | .message')"
