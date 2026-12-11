BIN := $(CURDIR)/.bin
TFPLUGINDOCS := github.com/hashicorp/terraform-plugin-docs/cmd/tfplugindocs@v0.24.0

.PHONY: build test testacc docs engines

# Format check, vet, and the provider binary the dev override points at.
build:
	@test -z "$$(gofmt -l .)" || { echo "gofmt needed:"; gofmt -l .; exit 1; }
	go vet ./...
	go build -o $(BIN)/provider/terraform-provider-togglebox .

engines:
	scripts/install-engines.sh

# Acceptance tests against the in-memory fake API, once per engine.
testacc: build engines
	TF_ACC=1 TF_ACC_TERRAFORM_PATH=$(BIN)/terraform go test ./... -count=1
	TF_ACC=1 TF_ACC_TERRAFORM_PATH=$(BIN)/tofu TF_ACC_PROVIDER_HOST=registry.opentofu.org go test ./... -count=1

test: testacc

# Regenerate docs/ from the schema and examples/.
docs: engines
	PATH="$(BIN):$$PATH" go run $(TFPLUGINDOCS) generate --provider-name togglebox
