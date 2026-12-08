.PHONY: build setup test vet lint fmt

build:
	go build -o bin/modelship ./cmd/modelship

test:
	go test -cover ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

install-yaml:
	go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.16.5 object crd rbac:roleName=modelship-manager paths=./api/v1alpha1 paths=./internal/controller output:crd:dir=config/crd output:rbac:dir=config/rbac
	@echo "now concatenate config/crd, config/rbac and config/manager into deploy/install.yaml"
