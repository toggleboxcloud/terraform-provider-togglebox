#!/bin/sh
# Download the pinned Terraform and OpenTofu CLIs into .bin/, verifying each
# against the publisher's SHA256SUMS file. Linux amd64/arm64 only.
set -eu
TERRAFORM_VERSION=${TERRAFORM_VERSION:-1.17.3}
TOFU_VERSION=${TOFU_VERSION:-1.13.11}

case $(uname -m) in x86_64) arch=amd64 ;; aarch64) arch=arm64 ;; *) echo "unsupported arch" >&2; exit 1 ;; esac
bin=$(cd "$(dirname "$0")/.." && pwd)/.bin
mkdir -p "$bin"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

fetch() { # name version zip sums-url zip-url
	[ -x "$bin/$1" ] && "$bin/$1" version | head -1 | grep -q "v$2\$" && return 0
	curl -fsSL -o "$tmp/$3" "$5"
	curl -fsSL -o "$tmp/sums" "$4"
	(cd "$tmp" && grep " $3\$" sums | sha256sum -c - >/dev/null)
	unzip -qo "$tmp/$3" "$1" -d "$bin"
	echo "installed $1 $2"
}

tf=terraform_${TERRAFORM_VERSION}_linux_${arch}.zip
fetch terraform "$TERRAFORM_VERSION" "$tf" \
	"https://releases.hashicorp.com/terraform/${TERRAFORM_VERSION}/terraform_${TERRAFORM_VERSION}_SHA256SUMS" \
	"https://releases.hashicorp.com/terraform/${TERRAFORM_VERSION}/$tf"

tofu=tofu_${TOFU_VERSION}_linux_${arch}.zip
fetch tofu "$TOFU_VERSION" "$tofu" \
	"https://github.com/opentofu/opentofu/releases/download/v${TOFU_VERSION}/tofu_${TOFU_VERSION}_SHA256SUMS" \
	"https://github.com/opentofu/opentofu/releases/download/v${TOFU_VERSION}/$tofu"
