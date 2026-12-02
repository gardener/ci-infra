# SPDX-FileCopyrightText: Contributors to the Gardener project
#
# SPDX-License-Identifier: Apache-2.0



REGISTRY            := $(shell cat .REGISTRY 2>/dev/null)
PUSH_LATEST_TAG     := true
VERSION             := v$(shell date '+%Y%m%d')-$(shell git rev-parse --short HEAD)

IMG_CHERRYPICKER := cherrypicker
REG_CHERRYPICKER := $(REGISTRY)/$(IMG_CHERRYPICKER)
IMG_JOB_FORKER := job-forker
REG_JOB_FORKER := $(REGISTRY)/$(IMG_JOB_FORKER)
IMG_RELEASE_HANDLER := release-handler
REG_RELEASE_HANDLER  := $(REGISTRY)/$(IMG_RELEASE_HANDLER)
IMG_BRANCH_CLEANER := branch-cleaner
REG_BRANCH_CLEANER  := $(REGISTRY)/$(IMG_BRANCH_CLEANER)
IMG_PERIBOLOS_CHECK_CONFIG := peribolos-checkconfig
REG_PERIBOLOS_CHECK_CONFIG  := $(REGISTRY)/$(IMG_PERIBOLOS_CHECK_CONFIG)
IMG_OWNERS_ALIASES_BUMPER := owners-aliases-bumper
REG_OWNERS_ALIASES_BUMPER  := $(REGISTRY)/$(IMG_OWNERS_ALIASES_BUMPER)
IMG_RENOVATE_PRESUBMIT_GENERATOR := renovate-presubmit-generator
REG_RENOVATE_PRESUBMIT_GENERATOR  := $(REGISTRY)/$(IMG_RENOVATE_PRESUBMIT_GENERATOR)
IMG_COMMENTER := commenter
REG_COMMENTER := $(REGISTRY)/$(IMG_COMMENTER)
IMG_PROTECT_RESTRICTED_PROW_LABELS := protect-restricted-prow-labels
REG_PROTECT_RESTRICTED_PROW_LABELS := $(REGISTRY)/$(IMG_PROTECT_RESTRICTED_PROW_LABELS)
IMG_KUBECONFIG_CA_UPDATER := kubeconfig-ca-updater
REG_KUBECONFIG_CA_UPDATER := $(REGISTRY)/$(IMG_KUBECONFIG_CA_UPDATER)

#########################################
# Tools                                 #
#########################################

TOOLS_DIR := hack/tools
include hack/tools.mk


#################################################################
# Rules related to binary build, Docker image build and release #
#################################################################
.PHONY: docker-images
docker-images:
ifeq ("$(REGISTRY)", "")
	@echo "Please set your docker registry in REGISTRY variable or .REGISTRY file first."; false;
endif
	@echo "Building docker images with version and tag $(VERSION)"
	@docker build -t $(REG_CHERRYPICKER):$(VERSION) -t $(REG_CHERRYPICKER):latest -f Dockerfile --target $(IMG_CHERRYPICKER) .
	@docker build -t $(REG_JOB_FORKER):$(VERSION) -t $(REG_JOB_FORKER):latest -f Dockerfile --target $(IMG_JOB_FORKER) .
	@docker build -t $(REG_RELEASE_HANDLER):$(VERSION) -t $(REG_RELEASE_HANDLER):latest -f Dockerfile --target $(IMG_RELEASE_HANDLER) .
	@docker build -t $(REG_BRANCH_CLEANER):$(VERSION) -t $(REG_BRANCH_CLEANER):latest -f Dockerfile --target $(IMG_BRANCH_CLEANER) .
	@docker build -t $(REG_PERIBOLOS_CHECK_CONFIG):$(VERSION) -t $(REG_PERIBOLOS_CHECK_CONFIG):latest -f Dockerfile --target $(IMG_PERIBOLOS_CHECK_CONFIG) .
	@docker build -t $(REG_OWNERS_ALIASES_BUMPER):$(VERSION) -t $(REG_OWNERS_ALIASES_BUMPER):latest -f Dockerfile --target $(IMG_OWNERS_ALIASES_BUMPER) .
	@docker build -t $(REG_RENOVATE_PRESUBMIT_GENERATOR):$(VERSION) -t $(REG_RENOVATE_PRESUBMIT_GENERATOR):latest -f Dockerfile --target $(IMG_RENOVATE_PRESUBMIT_GENERATOR) .
	@docker build -t $(REG_COMMENTER):$(VERSION) -t $(REG_COMMENTER):latest -f Dockerfile --target $(IMG_COMMENTER) .
	@docker build -t $(REG_PROTECT_RESTRICTED_PROW_LABELS):$(VERSION) -t $(REG_PROTECT_RESTRICTED_PROW_LABELS):latest -f Dockerfile --target $(IMG_PROTECT_RESTRICTED_PROW_LABELS) .
	@docker build -t $(REG_KUBECONFIG_CA_UPDATER):$(VERSION) -t $(REG_KUBECONFIG_CA_UPDATER):latest -f Dockerfile --target $(IMG_KUBECONFIG_CA_UPDATER) .

.PHONY: docker-push
docker-push:
ifeq ("$(REGISTRY)", "")
	@echo "Please set your docker registry in REGISTRY variable or .REGISTRY file first."; false;
endif
	@if ! docker images $(REG_CHERRYPICKER) | awk '{ print $$2 }' | grep -q -F $(VERSION); then echo "$(REG_CHERRYPICKER) version $(VERSION) is not yet built. Please run 'make docker-images'"; false; fi
	@if ! docker images $(REG_JOB_FORKER) | awk '{ print $$2 }' | grep -q -F $(VERSION); then echo "$(REG_JOB_FORKER) version $(VERSION) is not yet built. Please run 'make docker-images'"; false; fi
	@if ! docker images $(REG_RELEASE_HANDLER) | awk '{ print $$2 }' | grep -q -F $(VERSION); then echo "$(REG_RELEASE_HANDLER) version $(VERSION) is not yet built. Please run 'make docker-images'"; false; fi
	@if ! docker images $(REG_BRANCH_CLEANER) | awk '{ print $$2 }' | grep -q -F $(VERSION); then echo "$(REG_BRANCH_CLEANER) version $(VERSION) is not yet built. Please run 'make docker-images'"; false; fi
	@if ! docker images $(REG_PERIBOLOS_CHECK_CONFIG) | awk '{ print $$2 }' | grep -q -F $(VERSION); then echo "$(REG_PERIBOLOS_CHECK_CONFIG) version $(VERSION) is not yet built. Please run 'make docker-images'"; false; fi
	@if ! docker images $(REG_OWNERS_ALIASES_BUMPER) | awk '{ print $$2 }' | grep -q -F $(VERSION); then echo "$(REG_OWNERS_ALIASES_BUMPER) version $(VERSION) is not yet built. Please run 'make docker-images'"; false; fi
	@if ! docker images $(REG_RENOVATE_PRESUBMIT_GENERATOR) | awk '{ print $$2 }' | grep -q -F $(VERSION); then echo "$(REG_RENOVATE_PRESUBMIT_GENERATOR) version $(VERSION) is not yet built. Please run 'make docker-images'"; false; fi
	@if ! docker images $(REG_COMMENTER) | awk '{ print $$2 }' | grep -q -F $(VERSION); then echo "$(REG_COMMENTER) version $(VERSION) is not yet built. Please run 'make docker-images'"; false; fi
	@if ! docker images $(REG_PROTECT_RESTRICTED_PROW_LABELS) | awk '{ print $$2 }' | grep -q -F $(VERSION); then echo "$(REG_PROTECT_RESTRICTED_PROW_LABELS) version $(VERSION) is not yet built. Please run 'make docker-images'"; false; fi
	@if ! docker images $(REG_KUBECONFIG_CA_UPDATER) | awk '{ print $$2 }' | grep -q -F $(VERSION); then echo "$(REG_KUBECONFIG_CA_UPDATER) version $(VERSION) is not yet built. Please run 'make docker-images'"; false; fi
	@docker push $(REG_CHERRYPICKER):$(VERSION)
	@docker push $(REG_JOB_FORKER):$(VERSION)
	@docker push $(REG_RELEASE_HANDLER):$(VERSION)
	@docker push $(REG_BRANCH_CLEANER):$(VERSION)
	@docker push $(REG_PERIBOLOS_CHECK_CONFIG):$(VERSION)
	@docker push $(REG_OWNERS_ALIASES_BUMPER):$(VERSION)
	@docker push $(REG_RENOVATE_PRESUBMIT_GENERATOR):$(VERSION)
	@docker push $(REG_COMMENTER):$(VERSION)
	@docker push $(REG_PROTECT_RESTRICTED_PROW_LABELS):$(VERSION)
	@docker push $(REG_KUBECONFIG_CA_UPDATER):$(VERSION)
ifeq ("$(PUSH_LATEST_TAG)", "true")
	@docker push $(REG_CHERRYPICKER):latest
	@docker push $(REG_JOB_FORKER):latest
	@docker push $(REG_RELEASE_HANDLER):latest
	@docker push $(REG_BRANCH_CLEANER):latest
	@docker push $(REG_PERIBOLOS_CHECK_CONFIG):latest
	@docker push $(REG_OWNERS_ALIASES_BUMPER):latest
	@docker push $(REG_RENOVATE_PRESUBMIT_GENERATOR):latest
	@docker push $(REG_COMMENTER):latest
	@docker push $(REG_PROTECT_RESTRICTED_PROW_LABELS):latest
	@docker push $(REG_KUBECONFIG_CA_UPDATER):latest
endif


#####################################################################
# Rules for verification, formatting, linting, testing and cleaning #
#####################################################################

.PHONY: check
check: $(GOIMPORTS) $(GOLANGCI_LINT)
	@hack/check.sh --golangci-lint-config=./.golangci.yaml ./prow/...

.PHONY: tidy
tidy:
	@echo "> Tidy"
	@GO111MODULE=on go mod tidy

.PHONY: test
test:
	@./hack/test.sh ./prow/...

.PHONY: test-cov
test-cov:
	@./hack/test-cover.sh ./prow/...

.PHONY: verify
verify: check test verify-tidy

.PHONY: verify-tidy
verify-tidy: tidy
	@echo "> Verify tidy"
	@if !(git diff --quiet HEAD -- go.sum go.mod); then \
		echo "go module files are out of date, please run 'make tidy'"; exit 1; \
	fi
