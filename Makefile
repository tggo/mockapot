build:
	go build -o bin/mockapot ./cmd/mockapot
test:
	go test ./...

cover:
	sh scripts/cover.sh

# Native Go fuzz tests, one target at a time (go test allows one -fuzz per run).
# make fuzz FUZZTIME=2m. A failure leaves its input in <pkg>/testdata/fuzz/<Name>/.
FUZZTIME ?= 30s
FUZZ_TARGETS = \
	./internal/jsonpath:FuzzFind \
	./internal/stub:FuzzTemplate ./internal/stub:FuzzMapping ./internal/stub:FuzzMatcher \
	./internal/stub:FuzzBodyPattern ./internal/stub:FuzzParseLatency ./internal/stub:FuzzParseChaos \
	./internal/resource:FuzzPattern ./internal/resource:FuzzRender ./internal/resource:FuzzPaths ./internal/resource:FuzzRules \
	./internal/server:FuzzRefMatch ./internal/server:FuzzLabelNames ./internal/server:FuzzIDs ./internal/server:FuzzImportHAR ./internal/server:FuzzGQLRepoQuery \
	./internal/gitrepo:FuzzValidInputs ./internal/gitrepo:FuzzRepoRoute \
	.:FuzzRedact

fuzz:
	@for t in $(FUZZ_TARGETS); do \
		pkg=$${t%%:*}; name=$${t##*:}; \
		echo "== $$name ($$pkg, $(FUZZTIME))"; \
		go test -run='^$$' -fuzz="^$$name\$$" -fuzztime=$(FUZZTIME) $$pkg || exit 1; \
	done
