unit-test:
	@bash -c 'eval "$$(cd ../.. && tools/get-project-ci-params.sh gofsutil)"; GITHUB_OUTPUT=/dev/null ../../.github/actions/go-code-tester/entrypoint.sh "$$CODE_COVERAGE_TARGET" "." "$$SKIP_LIST" "true" "$$SKIP_TEST" "$$RUN_TEST" "$$EXCLUDE_DIRECTORIES"'

clean:
	rm -f go-code-tester *.log *.out cover*
