#!/bin/bash
# Verify and publish fixtures from a non-main branch without credentials.
set -euo pipefail
image=${1:?usage: bash devbox/workflow-smoke.sh IMAGE}
scratch=$(mktemp -d "${TMPDIR:-/tmp}/minions-workflow.XXXXXX")
trap 'rm -r -- "$scratch"' EXIT
mkdir "$scratch/source"
cd "$scratch/source"
git init -qb release/default
printf '# Sample\n' > README.md
printf 'module example.org/example\n\ngo 1.24\n' > go.mod
printf 'package example\n\nfunc value() int { return 1 }\n' > example.go
printf 'package example\nimport "testing"\nfunc TestValue(t *testing.T) { if value() < 1 { t.Fatal("value less than 1") } }\n' > example_test.go
printf '{"name":"sample","version":"1.0.0","scripts":{"test":"node --test"}}\n' > package.json
printf '{"name":"sample","version":"1.0.0","lockfileVersion":3,"requires":true,"packages":{"":{"name":"sample","version":"1.0.0"}}}\n' > package-lock.json
printf 'require("node:assert").equal(1, 1)\n' > example.test.js
printf '[sample]\n' > sample.toml
printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: example\n' > sample.yaml
mkdir -p services/nested
printf 'module example.org/nested\n\ngo 1.24\n' > services/nested/go.mod
printf 'package nested\n\nfunc value() int { return 1 }\n' > services/nested/value.go
printf 'package nested\nimport "testing"\nfunc TestValue(t *testing.T) { if value() != 1 { t.Fatal("unexpected value") } }\n' > services/nested/value_test.go
git add .
git -c user.name=Test -c user.email=test@example.org commit -qm initial
base=$(git rev-parse HEAD)

run_case() {
    local file=$1 change=$2 expected=$3 expected_exit=${4:-0} network=${5:-none} actual=0
    if [[ -n "$change" ]]; then
        printf '%s\n' "$change" >> "$file"
    else
        rm -- "$file"
    fi
    git diff --binary > "$scratch/patch.diff"
    git show "HEAD:$file" > "$file"
    : > "$scratch/result"
    chmod 666 "$scratch/result"
    docker run --rm --cap-drop ALL --security-opt no-new-privileges --read-only --network "$network" \
        --tmpfs /workspace:exec,uid=1000,gid=1000 --tmpfs /tmp:mode=1777 \
        --mount "type=bind,src=$scratch/source,dst=/fixture,readonly" \
        --mount "type=bind,src=$scratch/patch.diff,dst=/task/patch.diff,readonly" \
        --mount "type=bind,src=$scratch/result,dst=/dev/termination-log" \
        -e WORKFLOW_BASE="$base" -e WORKFLOW_REPO=example/project \
        -e WORKFLOW_TARGET=release/default -e WORKFLOW_STEP=verify \
        --entrypoint /bin/bash "$image" -ec '
            mkdir /workspace/repo
            cd /workspace/repo
            git init -q
            git -c safe.directory=/fixture fetch -q /fixture refs/heads/release/default
            /opt/minions/workflow.sh
        ' || actual=$?
    [[ "$actual" == "$expected_exit" ]]
    if [[ -n "$expected" ]]; then
        grep -Ex "$expected" "$scratch/result"
    else
        test ! -s "$scratch/result"
    fi
}

run_publish() {
    local id=00000000-0000-4000-8000-000000000001 tree=$1 head first_head="" attempt
    local subject='docs: explain character filter options'
    local remote="$scratch/remote-$tree.git"
    printf '%s' "$subject" > "$scratch/subject.txt"
    git clone --quiet --bare . "$remote"
    for attempt in 1 2; do
        : > "$scratch/result"
        docker run --rm --cap-drop ALL --security-opt no-new-privileges --read-only --network none \
            --tmpfs /workspace:exec,uid=1000,gid=1000 --tmpfs /tmp:mode=1777 \
            --mount "type=bind,src=$remote,dst=/remote.git" \
            --mount "type=bind,src=$scratch/patch.diff,dst=/task/patch.diff,readonly" \
            --mount "type=bind,src=$scratch/subject.txt,dst=/task/subject.txt,readonly" \
            --mount "type=bind,src=$scratch/result,dst=/dev/termination-log" \
            -e GIT_CONFIG_COUNT=1 -e GIT_CONFIG_KEY_0=url.file:///remote.git.insteadOf \
            -e GIT_CONFIG_VALUE_0=https://github.com/example/project.git \
            -e WORKFLOW_BASE="$base" -e WORKFLOW_REPO=example/project \
            -e WORKFLOW_TARGET=release/default -e WORKFLOW_STEP=publish \
            -e WORKFLOW_ID="$id" -e WORKFLOW_TREE="$tree" \
            --entrypoint /opt/minions/workflow.sh "$image"
        head=$(git --git-dir="$remote" rev-parse "refs/heads/minion/$id")
        [[ "$(cat "$scratch/result")" == "$head" ]]
        [[ "$(git --git-dir="$remote" rev-parse "$head^{tree}")" == "$tree" ]]
        [[ "$(git --git-dir="$remote" rev-parse "$head^")" == "$base" ]]
        [[ "$(git --git-dir="$remote" show -s --format=%s "$head")" == "$subject" ]]
        [[ "$(git --git-dir="$remote" rev-parse refs/heads/release/default)" == "$base" ]]
        if [[ -z "$first_head" ]]; then
            first_head=$head
        else
            [[ "$head" == "$first_head" ]]
        fi
    done
}

run_case README.md 'A docs change.' 'docs:[a-f0-9]{40}'
run_publish "$(cut -d: -f2 "$scratch/result")"
run_case sample.yaml '' 'yaml-deletions:[a-f0-9]{40}'
run_publish "$(cut -d: -f2 "$scratch/result")"
# Edited YAML resolves the pinned parser through the same Go proxy as Go tests.
run_case sample.yaml 'data: {key: value}' 'yaml:[a-f0-9]{40}' 0 bridge
run_case sample.yaml $'---\ndata: [unterminated' 'verify:yaml-syntax' 1 bridge
run_case example.go 'func extra() int { return 2 }' 'go:[a-f0-9]{40}'
run_case services/nested/value.go 'func extra() int { return 2 }' 'go:[a-f0-9]{40}'
run_case services/nested/value_test.go 'func TestFailure(t *testing.T) { t.Fatal("regression") }' 'verify:go-tests' 1
run_case example.test.js 'require("node:assert").equal(2, 2)' 'npm:[a-f0-9]{40}'
run_case sample.toml 'value = 1' 'unsupported:file-type' 1
run_case example.test.js 'require("node:assert").equal(1, 2)' '' 1
run_case package.json '{"protected":true}' '' 1
