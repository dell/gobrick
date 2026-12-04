unit-test:
	@bash -c 'eval "$$(cd ../.. && tools/get-project-ci-params.sh gobrick)"; GITHUB_OUTPUT=/dev/null ../../.github/actions/go-code-tester/entrypoint.sh "$$CODE_COVERAGE_TARGET" "." "$$SKIP_LIST" "true" "$$SKIP_TEST" "$$RUN_TEST" "$$EXCLUDE_DIRECTORIES"'

check:
	gofmt -w ./.
	golint ./...
	go vet

gocover:
	go tool cover -html=c.out
