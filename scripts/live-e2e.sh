#!/bin/bash
# Live end-to-end run of examples/complete against a real service.
# It creates and destroys a billable VM, network, volume and floating IP.
#
#   scripts/live-e2e.sh terraform            # full lifecycle
#   scripts/live-e2e.sh tofu --interrupt     # also kill an apply mid-create first
#
# Needs: TOGGLEBOX_API_TOKEN, TOGGLEBOX_SERVICE_ID, TOGGLEBOX_PUBLIC_NETWORK_ID,
# TOGGLEBOX_VNET_TEMPLATE_ID. Optional: TOGGLEBOX_URL, TOGGLEBOX_TEMPLATE_NAME.
# Run `make build engines` first. Everything it creates is named tf-acc-*.
# The working directory, with state and logs, is kept under .bin/live/.
set -euo pipefail

engine=${1:?usage: live-e2e.sh <terraform|tofu> [--interrupt]}
interrupt=${2:-}
root=$(cd "$(dirname "$0")/.." && pwd)
E="$root/.bin/$engine"
api="${TOGGLEBOX_URL:-https://manage.togglebox.com}/api/service/${TOGGLEBOX_SERVICE_ID:?}"
name="tf-acc-${engine:0:2}$RANDOM"
work="$root/.bin/live/$name"
mkdir -p "$work"

cat > "$work/dev.tfrc" <<RC
provider_installation {
  dev_overrides {
    "toggleboxcloud/togglebox" = "$root/.bin/provider"
    "registry.opentofu.org/toggleboxcloud/togglebox" = "$root/.bin/provider"
  }
  direct {}
}
RC
export TF_CLI_CONFIG_FILE="$work/dev.tfrc" TF_IN_AUTOMATION=1
cp "$root/examples/complete/main.tf" "$work/"
ssh-keygen -q -t ed25519 -N '' -C "$name" -f "$work/key"
cat > "$work/terraform.tfvars" <<VARS
service_id          = $TOGGLEBOX_SERVICE_ID
name                = "$name"
public_network_id   = ${TOGGLEBOX_PUBLIC_NETWORK_ID:?}
network_template_id = ${TOGGLEBOX_VNET_TEMPLATE_ID:?}
ssh_public_key      = "$(cat "$work/key.pub")"
VARS
if [ -n "${TOGGLEBOX_TEMPLATE_NAME:-}" ]; then
	printf 'template_name = "%s"\n' "$TOGGLEBOX_TEMPLATE_NAME" >> "$work/terraform.tfvars"
fi
cd "$work"

step() { printf '\n=== %s: %s\n' "$engine" "$*"; }
get() { curl -fsS -H "Authorization: Bearer $TOGGLEBOX_API_TOKEN" "$api$1"; }
# count <route> <list key> <name field>: objects whose name starts with $name
count() {
	get "$1" | python3 -c '
import json, sys
rows = json.load(sys.stdin)[sys.argv[1]]
rows = rows.values() if isinstance(rows, dict) else rows
print(sum(1 for r in rows if str(r.get(sys.argv[2]) or "").startswith(sys.argv[3])))' "$2" "$3" "$name"
}
run() { # run <log> <engine args...>: fail with the log's tail
	local log=$1
	shift
	"$E" "$@" > "$log" 2>&1 || { tail -40 "$log"; echo "FAIL: $engine $1"; exit 1; }
}
empty_plan() {
	"$E" plan -no-color -detailed-exitcode "$@" > plan.log 2>&1 || { cat plan.log; echo "FAIL: plan is not empty"; exit 1; }
}
vm_id() { "$E" output -raw vm_id; }

if [ "$interrupt" = "--interrupt" ]; then
	step "interrupted apply: create everything but the VM, then kill the apply while the VM is being created"
	run targets.log apply -no-color -auto-approve -target=togglebox_ssh_key.deploy -target=togglebox_security_group.web \
		-target=togglebox_private_network.backend -target=togglebox_volume.data -target=togglebox_floating_ip.vip
	setsid "$E" apply -no-color -auto-approve > interrupted.log 2>&1 &
	pid=$!
	for _ in $(seq 1 120); do
		if interrupted_vm=$(get '/vms?fresh=1' | python3 -c '
import json, sys
rows = json.load(sys.stdin)["vms"]
rows = rows.values() if isinstance(rows, dict) else rows
print(next((r["ID"] for r in rows if r.get("hostname") == sys.argv[1]), ""))' "$name-web") && [ -n "$interrupted_vm" ]; then
			break
		fi
		kill -0 "$pid" 2>/dev/null || { cat interrupted.log; echo "FAIL: apply ended before the VM appeared"; exit 1; }
		sleep 2
	done
	kill -9 -- "-$pid"
	wait "$pid" 2>/dev/null || true
	[ -n "$interrupted_vm" ] || { cat interrupted.log; echo "FAIL: the VM never appeared before the kill"; exit 1; }
	state=$("$E" state list)
	if grep -Fxq 'togglebox_vm.web' <<< "$state"; then
		echo "FAIL: the VM reached state before the kill"
		exit 1
	fi
	echo "killed the apply: VM $interrupted_vm exists on the platform and is absent from state"
fi

step "apply"
run apply.log apply -no-color -auto-approve -lock=false
grep -E "Adopted an existing VM|Apply complete" apply.log || true
[ "$(count /vms vms hostname)" = 1 ] || { echo "FAIL: expected exactly one VM named $name-*"; exit 1; }
vm=$(vm_id)
if [ "$interrupt" = "--interrupt" ] && [ "$vm" != "$interrupted_vm" ]; then
	echo "FAIL: resumed apply returned VM $vm, expected $interrupted_vm"
	exit 1
fi

step "second plan is empty"
empty_plan

step "import every resource into empty state"
"$E" state pull > state.json
python3 - > imports.txt <<'PY'
import json
ids = {"togglebox_ssh_key": ["name"], "togglebox_volume_attachment": ["vm_id", "volume_id"],
       "togglebox_floating_ip_attachment": ["floating_ip_id", "vm_id"],
       "togglebox_security_group_attachment": ["vm_id", "nic_id", "security_group_id"],
       "togglebox_backup_schedule": ["vm_id"]}
for r in json.load(open("state.json"))["resources"]:
    if r["mode"] != "managed":
        continue
    a = r["instances"][0]["attributes"]
    print(f'{r["type"]}.{r["name"]}', "/".join(str(a[k]) for k in ["service_id"] + ids.get(r["type"], ["id"])))
PY
while read -r addr id; do run state-rm.log state rm "$addr"; done < imports.txt
while read -r addr id; do run import.log import -no-color "$addr" "$id"; done < imports.txt
run plan.log plan -no-color
if grep -E "must be replaced|will be destroyed|will be created" plan.log; then echo "FAIL: import leads to a replacement"; exit 1; fi
run apply.log apply -no-color -auto-approve
empty_plan
[ "$(vm_id)" = "$vm" ] || { echo "FAIL: the VM changed across the import"; exit 1; }

step "resize in place"
run apply.log apply -no-color -auto-approve -var vm_cpu=2 -var vm_memory=2
empty_plan -var vm_cpu=2 -var vm_memory=2
[ "$(vm_id)" = "$vm" ] || { echo "FAIL: the resize replaced the VM"; exit 1; }

step "destroy"
run destroy.log destroy -no-color -auto-approve -var vm_cpu=2 -var vm_memory=2
left=0
for check in "/vms vms hostname" "/volumes volumes name" "/private-networks private_networks name" \
	"/floating-ips floating_ips label" "/security-groups security_groups name" "/ssh-keys ssh_keys name"; do
	# shellcheck disable=SC2086
	n=$(count $check)
	[ "$n" = 0 ] || { echo "FAIL: $n left behind in ${check%% *}"; left=1; }
done
[ "$left" = 0 ] || exit 1
echo "PASS: $engine $("$E" version | head -1) on $name"
