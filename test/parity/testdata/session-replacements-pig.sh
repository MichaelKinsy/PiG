#!/usr/bin/env bash
set -euo pipefail
output=$(PIG_RUNTIME_REPLACEMENT_PROBE=1 ./test/parity/testdata/prebuilt-go-test.sh ./coding -run '^(TestRuntimeOriginal|TestAgentSessionRuntimeOriginalAssistantReplacement|TestSwitchSessionCreatesTheDestinationDirectoryLikePi|TestRuntimeKeepsCustomSessionDirAcrossResumeNewAndFork)' -count=1 -v 2>&1) || { printf '%s\n' "$output"; exit 1; }
# These are independent original cases. Each marker is emitted only after its full production-path assertions pass.
for site in 126 167 217 236 254 278 311 356 391 440 453 493 605 610 682; do
  printf '%s\n' "$output" | grep "^RUNTIME_ORIGINAL \[\"runtime\",$site,"
done
printf '%s\n' "$output" | grep '^BRANCHING_ORACLE '
