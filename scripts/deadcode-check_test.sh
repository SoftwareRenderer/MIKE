#!/usr/bin/env bash
# Tests for pass 3 of scripts/deadcode-check.sh. Run: scripts/deadcode-check_test.sh
#
# A ratchet has two failure modes and both are pinned, the way scripts/archgate/archgate_test.go pins
# its rules: it lets a new violation through, and it stops matching so a real violation reads as clean.
# The second is the one that survives review, so every case states the counts it expects — a matcher
# that went blind examines zero declarations, which fails here instead of printing "clean".
#
# The cases run against a planted tree through --root, because the pass has to be shown a violation to
# prove it looks for one. The tree this repo holds is asserted separately: clean, with every allowlist
# entry still matching a declaration.
#
# The base fixture carries one declaration per OVERBROAD_ALLOWLIST entry, so a clean case reads 0 stale
# and the stale case is one deleted file rather than nine. Each case plants what it needs and takes it
# back out, so a count states one thing.
set -uo pipefail

cd "$(dirname "$0")/.."
CHECK=scripts/deadcode-check.sh
fail=0
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

tree() { # name — a fixture holding exactly the allowlist's declarations
	local dir="$work/$1"
	mkdir -p "$dir/backend/extensions" "$dir/backend/mcp" "$dir/backend/types"
	cat >"$dir/backend/extensions/manifest_validate.go" <<'GO'
package extensions

type StringToken struct {
	Escapes   bool `json:"escapes,omitzero"`
	Multiline bool `json:"multiline,omitzero"`
}

type UIConfig struct {
	InjectionPoints []string `json:"injection_points,omitempty"`
}

type AgentConfig struct {
	SetupInfo string `json:"setup_info,omitempty"`
}

type SchemaProp struct {
	Minimum *float64 `json:"minimum,omitzero"`
	Maximum *float64 `json:"maximum,omitzero"`
}
GO
	cat >"$dir/backend/mcp/probe.go" <<'GO'
package mcp

type TestAnswer struct {
	Dropped int `json:"dropped,omitzero"`
}
GO
	cat >"$dir/backend/types/git_log.go" <<'GO'
package types

type GitLogResponse struct {
	OriginTip string `json:"origin_tip,omitempty"`
}
GO
	cat >"$dir/backend/types/agent_url.go" <<'GO'
package types

const AgentURLPrefix = "agent://"
GO
	printf '%s\n' "$dir"
}

run() { bash "$CHECK" --root "$1" 2>&1; }
sum_of() { printf '%s\n' "$1" | grep '^over-broad pass:'; }
# field pulls one number out of the tally line by the label it sits against. The label is matched
# literally, so a case that asks for a label the pass does not print gets an empty answer and fails.
field() { # text label
	local re="([0-9]+) $2"
	if [[ "$1" =~ $re ]]; then printf '%s\n' "${BASH_REMATCH[1]}"; fi
}

expect_is() { # name expected actual why output
	if [[ "$2" == "$3" ]]; then
		echo "ok   $1"
	else
		echo "FAIL $1: got '$3', want '$2' — $4"
		printf '%s\n' "$5" | sed 's/^/       /'
		fail=1
	fi
}

expect_has() { # name needle output
	if grep -q -- "$2" <<<"$3"; then
		echo "ok   $1"
	else
		echo "FAIL $1: no '$2' in the output"
		printf '%s\n' "$3" | sed 's/^/       /'
		fail=1
	fi
}

expect_missing() { # name needle output
	if grep -q -- "$2" <<<"$3"; then
		echo "FAIL $1: '$2' appeared and should not have"
		printf '%s\n' "$3" | sed 's/^/       /'
		fail=1
	else
		echo "ok   $1"
	fi
}

# --- the base tree: clean, and the scanners saw what is there ------------------------------------
base="$(tree base)"
out="$(run "$base")"; sum="$(sum_of "$out")"
expect_is "a clean fixture reports no unexplained declaration" 0 "$(field "$sum" unexplained)" \
	"a clean tree must read clean" "$out"
expect_is "a clean fixture reports no stale allowlist entry" 0 "$(field "$sum" stale)" \
	"every OVERBROAD_ALLOWLIST entry must match its planted declaration" "$out"
# The anti-blindness assertions: these are the declarations the fixture holds. A scanner that stopped
# matching reports 0 here, which is the failure a clean-looking gate hides.
expect_is "the field scanner examined every planted field" 8 "$(field "$sum" "fields read")" \
	"the struct scanner lost a shape" "$out"
# The nine allowlisted declarations are the only declarations named at home, so the tally of hits is the
# allowlist's own size: a scanner that missed them would read clean for the wrong reason.
expect_is "the only declarations named at home are the allowlisted declarations" 9 \
	"$(field "$sum" "named only at home")" "the scanners mis-counted what they read" "$out"

# --- category A: an exported const or var named only by its own file ------------------------------
cat >"$base/backend/home.go" <<'GO'
package backend

const HomeOnly = 1

var homeTotal = HomeOnly
GO
out="$(run "$base")"; sum="$(sum_of "$out")"
expect_is "a const named only at home is one unexplained declaration" 1 "$(field "$sum" unexplained)" \
	"the pass stopped reading the file that declares it" "$out"
expect_has "the hit names the const" "HomeOnly" "$out"

cat >"$base/backend/reader.go" <<'GO'
package backend

var outsideReads = HomeOnly
GO
out="$(run "$base")"; sum="$(sum_of "$out")"
expect_is "a second file naming the const clears it" 0 "$(field "$sum" unexplained)" \
	"a name read across files is not over-broad" "$out"
expect_missing "the cleared const is not reported" "DEAD.*HomeOnly" "$out"

# A _test.go is in scope as a reader, so a test seam is not a violation.
rm "$base/backend/reader.go"
cat >"$base/backend/home_test.go" <<'GO'
package backend

var TestSeam = HomeOnly
GO
out="$(run "$base")"; sum="$(sum_of "$out")"
expect_is "a test file in the same package counts as a reader" 0 "$(field "$sum" unexplained)" \
	"tests are in the use scope, as the header states" "$out"
rm "$base/backend/home.go" "$base/backend/home_test.go"

# A block member is a declaration of its own, matched the same way.
cat >"$base/backend/block.go" <<'GO'
package backend

const (
	BlockMember = 1
	blockOther  = 2
)

func Count() int { return BlockMember + blockOther }
GO
out="$(run "$base")"; sum="$(sum_of "$out")"
expect_is "a const block member named only at home is reported" 1 "$(field "$sum" unexplained)" \
	"the block scanner stopped reading members" "$out"
expect_has "the hit names the block member" "BlockMember" "$out"
expect_missing "an unexported block member is not reported" "blockOther" "$out"
rm "$base/backend/block.go"

# --- category B: an exported field no selector spells --------------------------------------------
cat >"$base/backend/wire.go" <<'GO'
package backend

type Wire struct {
	Count int `json:"count"`
}
GO
out="$(run "$base")"; sum="$(sum_of "$out")"
expect_is "a field no selector names is one unexplained declaration" 1 "$(field "$sum" unexplained)" \
	"the field scanner stopped reading structs" "$out"
expect_has "the hit names Type.Field" "Wire.Count" "$out"
expect_has "the hit carries the tag, which is the reader's handle" 'json:"count"' "$out"

cat >"$base/backend/reader.go" <<'GO'
package backend

func Total(w Wire) int { return w.Count }
GO
out="$(run "$base")"; sum="$(sum_of "$out")"
expect_is "a selector anywhere clears the field" 0 "$(field "$sum" unexplained)" \
	"a field Go reads is not over-broad" "$out"
rm "$base/backend/reader.go"

# text/template reads a field through reflection by name, so the template's text is the reader.
mkdir -p "$base/prompts"
cat >"$base/prompts/report.tmpl" <<'TPL'
Count is {{ .Count }}
TPL
out="$(run "$base")"; sum="$(sum_of "$out")"
expect_is "a prompt template selecting the field clears it" 0 "$(field "$sum" unexplained)" \
	"the template scan stopped seeing .Name, so every template field reads as dead" "$out"
expect_missing "the template-read field is not reported" "DEAD.*Wire.Count" "$out"
rm -r "$base/prompts" "$base/backend/wire.go"

# --- the exemptions the category needs -----------------------------------------------------------
mkdir -p "$base/pkg/agent"
cat >"$base/pkg/agent/types.go" <<'GO'
package agent

type SessionStatsData struct {
	CacheMisses int `json:"cache_misses"`
}
GO
out="$(run "$base")"; sum="$(sum_of "$out")"
expect_is "a field in a cross-repo contract package is not a violation" 0 "$(field "$sum" unexplained)" \
	"another module reads this package, so no selector here can ever appear" "$out"
expect_has "the exemption says so" "another repository" "$out"
rm -r "$base/pkg"

# --- the reverse direction: an allowlist entry that matches nothing is stale ----------------------
rm "$base/backend/mcp/probe.go"
out="$(run "$base")"; sum="$(sum_of "$out")"
expect_is "an allowlist entry no declaration matches is stale" 1 "$(field "$sum" stale)" \
	"the stale check stopped looking" "$out"
expect_has "the stale entry is named" "backend/mcp/probe.go:TestAnswer.Dropped" "$out"
expect_has "the instruction says to delete it" "delete the entry and its reason" "$out"

# --- the tree this repo holds --------------------------------------------------------------------
out="$(bash "$CHECK" 2>&1)"; sum="$(sum_of "$out")"
expect_is "the real tree has no unexplained over-broad declaration" 0 "$(field "$sum" unexplained)" \
	"run scripts/deadcode-check.sh and fix what it names" "$out"
expect_is "the real tree's allowlist is entirely live" 0 "$(field "$sum" stale)" \
	"an entry that matches nothing must be deleted with its reason" "$out"
# Floors, not exact counts: the tree grows. A scanner that stopped matching falls under them.
consts="$(field "$sum" "consts/vars")"
fields="$(field "$sum" "fields read")"
if [[ "$consts" -lt 300 || "$fields" -lt 1000 ]]; then
	echo "FAIL the real tree examined only $consts consts/vars and $fields fields — a scanner went blind"
	fail=1
else
	echo "ok   the real tree's $consts consts/vars and $fields fields were examined"
fi

exit $fail
