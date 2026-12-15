#!/usr/bin/env bash
# Fail on dead code - but not on an accessor that exists only to be asserted on.
#
# deadcode must run from BOTH roots in one invocation: `deadcode .` walks only the server binary and
# reports pkg/bridge/protocol's constructors as unreachable, though they are reached from
# ./pkg/bridge/agent, the module's other main. AGENTS.md records the trap; encoding it here means it
# is not re-learned per session.
#
# A reported function whose name also appears in a _test.go in its own package is a test-only accessor.
# Those are listed as an explicit allowlist below rather than matched by a name pattern, so a NEW
# function reported here always fails the gate and must be deleted or justified here.
#
# Three passes. Pass 1 walks deadcode's call graph. Pass 2 reads the text instead, because the graph
# cannot see every dead method: deadcode counts a method live as soon as its type satisfies a used
# interface, so a method nothing calls still looks reachable. Pass 2's header says what it checks, and
# pass 3's header says what neither pass can see at all.
#
# Usage: scripts/deadcode-check.sh [--root DIR]
#   --root points every pass at another tree. scripts/deadcode-check_test.sh plants fixtures there.
#   It is a location, not a switch: no pass can be turned off.
set -euo pipefail

# Resolved before the tree is switched, because it is found relative to this script, not the tree.
DEADCODE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lint-tools.sh"
DEADCODE="$("$DEADCODE" path deadcode)"

ROOT_DIR="$PWD"
while [[ $# -gt 0 ]]; do
	case "$1" in
		--root) [[ -n "${2:-}" ]] || { echo "--root needs a directory" >&2; exit 2; }
			ROOT_DIR="$2"; shift 2 ;;
		*) echo "usage: scripts/deadcode-check.sh [--root DIR]" >&2; exit 2 ;;
	esac
done
[[ -d "$ROOT_DIR" ]] || { echo "--root: no such directory: $ROOT_DIR" >&2; exit 2; }
cd "$ROOT_DIR"

# Every main this tree builds, in one invocation so a function reachable from any of them is live:
# the server binary, the bridge's other main, and the script mains. The script mains belong here
# because this step is the only dead-code check that ever sees them — scripts/ is outside the
# build-and-test scope, so a declaration nothing calls there is measured nowhere else.
ROOTS=("." "./pkg/bridge/agent" "./scripts/archgate" "./scripts/i18nparity" "./scripts/sandboxprobe")

# Test-only accessors: "<package-dir>:<funcName>". Scoped by directory as well as name so
# allowing `Write` in pkg/logging cannot also excuse an unrelated `Write` elsewhere.
ALLOWLIST="
backend/agent/loader.go:RegisterAdapterFactory
backend/crypto/encryption.go:Derivations
backend/prompts/overlay.go:ActiveOverlay
pkg/logging/logging.go:TestSink
pkg/logging/logging.go:setOutput
pkg/logging/logging.go:Write
pkg/logging/logging.go:String
pkg/logging/logging.go:Reset
pkg/logging/logging.go:Lines
backend/auth/pairing.go:Live
backend/sandbox/build.go:ActiveBuildCount
backend/sandbox/sandbox.go:SetMountRoot
pkg/procterm/procterm.go:ProcessGone
backend/git/env.go:ExecutionFence
"

# pkg/logging, one reason each. deadcode walks a call graph, so it cannot see three legitimate shapes:
#   TestSink / setOutput   the log redirect a test captures through; reached only from _test.go.
#   Write                  satisfies io.Writer - slog's handler calls it through the interface, which a
#                          call-graph walk cannot see (same reason bridge's protocol constructors look
#                          dead).
#   String / Reset / Lines what a capturing test reads back.
#
# backend/agent: RegisterAdapterFactory is the mock-adapter seam backend/exec uses to hold that a
# sandboxed task probes the binary its own adapter named. Production always loads WASM, so no
# production path reaches it - and deleting it would put that test out of reach.
#
# backend/crypto: Derivations is how the one-KDF-per-Box test counts without measuring wall time.
# The same key bytes come out of every derivation, so comparing keys proves repeatability, not the
# count; a wall-time bound is the only other measurement and no Go test here may depend on timing.
#
# backend/auth: Live is how many pairing codes are outstanding. No route answers a count - a mint
# answers one code and a full set answers a refusal - so the boot decision a backend/server test owns
# ("an unpaired install prints a code, a paired one prints nothing") has no other read-back.
#
# backend/prompts: ActiveOverlay is the read side of SetOverlay. Which (dir, locale) pair the server
# installed is the wiring a backend/server test owns, and dir has no other read-back - ActiveLocale
# answers the locale alone.
#
# backend/sandbox: SetMountRoot aims the container mount at a test's own tree, which is the only way to
# stage a checkout at the path its own container mounts at (docs/confinement.md). main never calls it, so
# production runs on the value MountRootPath() answers by itself.
#
# pkg/procterm: ProcessGone answers whether a pid is gone, which nothing production asks. The three waits
# on it are backend/exec's and the bridge's bash-stream tests and this package's own.
#
# backend/git: ExecutionFence is the fence read as a list. Every git child gets it through Env(), which
# appends it last, so the only reader of the list itself is the shape test that counts the numbered keys
# against GIT_CONFIG_COUNT — the pair a fixture's widen cannot be allowed to disagree with.

is_allowed() {
	local file="$1" name="$2" entry
	for entry in $ALLOWLIST; do
		[[ "$entry" == "$file:$name" ]] && return 0
	done
	return 1
}

# A name referenced from a _test.go in the same directory is a test seam, not dead code. The allowlist
# stays the authority; this lookup only explains a hit, and catches an allowlist entry whose test has
# been deleted (that hit becomes unexplained again, which is correct).
test_referenced() {
	local dir="$1" name="$2"
	find "$dir" -maxdepth 1 -name '*_test.go' -print0 2>/dev/null |
		xargs -0 grep -lE "\b${name}\b" 2>/dev/null | grep -q . 
}

violations=0
hits=0
declare -A used=()

# -test is deliberately NOT passed: it counts test callers as reachability, which would hide the
# case this script filters on, and would also let a function used only by a deleted production path
# slip through.
while IFS= read -r line; do
	[[ -z "$line" ]] && continue
	hits=$((hits + 1))

	file="${line%%:*}"
	# Strip "path:line:col: unreachable func: " — taking the tail after the marker rather than the
	# last dot of the whole line, because a bare function name has no dot and `##*.` would then
	# hand back the entire line.
	func_part="${line##*func: }"
	name="${func_part##*.}"
	name="${name%%[ (]*}"
	dir="$(dirname "$file")"

	if is_allowed "$file" "$name"; then
		used["$file:$name"]=1
		printf '  ok   %-52s (test-only accessor)\n' "$file: $name"
		continue
	fi

	if test_referenced "$dir" "$name"; then
		printf '  note %-52s referenced by a test but not allowlisted\n' "$file: $name"
	fi

	printf '  DEAD %-52s %s\n' "$file" "$name"
	violations=$((violations + 1))
done < <("$DEADCODE" "${ROOTS[@]}" 2>/dev/null || true)

# The other direction: an entry for a function deadcode no longer reports guards nothing, and it
# will keep "explaining" a hit that a later edit makes real again. The check above only catches an
# entry whose test was deleted; this catches an entry whose hit disappeared.
stale=0
for entry in $ALLOWLIST; do
	[[ -n "${used[$entry]:-}" ]] && continue
	printf '  STALE %-52s allowlisted, but deadcode reports it as reachable\n' "$entry"
	stale=$((stale + 1))
done

rc=0

echo "deadcode: $hits unreachable reported, $violations unexplained, $stale stale allowlist entries"

if (( stale > 0 )); then
	cat >&2 <<-EOF
	$stale allowlist entries match no unreachable function. deadcode no longer reports them, so
	delete them from ALLOWLIST in scripts/deadcode-check.sh (and their reason comment).
	EOF
	rc=1
fi

if (( violations > 0 )); then
	cat >&2 <<-EOF
	deadcode found unreachable functions with no allowlist entry.
	Either delete them, or — if a test is the only caller — add "<file>:<name>" to ALLOWLIST in
	scripts/deadcode-check.sh with a sentence saying what the accessor observes.
	EOF
	rc=1
fi

# ---------------------------------------------------------------------------
# Pass 2: a method nothing calls.
#
# Calling a method needs a selector - `x.Name` - so if no file in scope ever writes `x.Name`, nothing
# can call that method. Scope: backend, pkg, scripts and the root package, which covers every main
# listed in ROOTS.
#
# Only production files are scanned for declarations; staticcheck reports methods on test types
# (U1000).
#
# Two gaps, and both make the pass report fewer methods rather than more. Whole-line comments are
# dropped before the scan, because a comment naming a method hides a real hit; comments after code, and block
# comments, are not dropped. And a method named like a struct field counts as used.

# Methods a dependency calls, so no file in this tree ever names one:
#   UnmarshalJSON   encoding/json calls it through json.Unmarshaler on any type declaring it.
#   WebAuthn*       go-webauthn reads a credential's user through the webauthn.User interface, which
#                   backend/auth's operator implements.
DEPENDENCY_ALLOWLIST="
UnmarshalJSON
WebAuthnID
WebAuthnName
WebAuthnDisplayName
WebAuthnCredentials
"

is_dependency_allowed() {
	local name="$1" entry
	for entry in $DEPENDENCY_ALLOWLIST; do
		[[ "$entry" == "$name" ]] && return 0
	done
	return 1
}

go_files=()
while IFS= read -r -d '' f; do
	go_files+=("$f")
done < <(find backend pkg scripts -name '*.go' -print0 2>/dev/null)
for f in *.go; do
	if [[ -f "$f" ]]; then go_files+=("$f"); fi
done

declare -A selected=()
while IFS= read -r n; do
	if [[ -n "$n" ]]; then selected["$n"]=1; fi
done < <(cat "${go_files[@]}" 2>/dev/null | grep -v '^[[:space:]]*//' |
	grep -ohE '\.[A-Za-z_][A-Za-z0-9_]*' | sed 's/^\.//' | sort -u || true)

never_called=0
call_violations=0
call_stale=0
methods=0
declare -A dependency_used=()

while IFS=: read -r file line rest; do
	case "$file" in *_test.go) continue ;; esac
	case "$rest" in 'func ('*) ;; *) continue ;; esac
	name="${rest#*) }"
	name="${name%%(*}"
	if [[ ! "$name" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]]; then continue; fi
	methods=$((methods + 1))
	if [[ -n "${selected[$name]:-}" ]]; then continue; fi
	never_called=$((never_called + 1))

	if is_dependency_allowed "$name"; then
		dependency_used["$name"]=1
		printf '  ok   %-52s (a dependency calls it)\n' "$file: $name"
		continue
	fi

	printf '  DEAD %-52s %s\n' "$file" "$name"
	call_violations=$((call_violations + 1))
done < <(grep -n '^func (' "${go_files[@]}" 2>/dev/null || true)

# An entry goes stale once this tree calls the name itself, the same way pass 1's entries go stale.
for entry in $DEPENDENCY_ALLOWLIST; do
	if [[ -z "${dependency_used[$entry]:-}" ]] && [[ -n "${selected[$entry]:-}" ]]; then
		printf '  STALE %-52s this tree calls it now; delete it from DEPENDENCY_ALLOWLIST\n' "$entry"
		call_stale=$((call_stale + 1))
	fi
done

printf 'selector pass: %d methods, %d never called, %d unexplained, %d stale allowlist entries\n' \
	"$methods" "$never_called" "$call_violations" "$call_stale"

if (( call_stale > 0 )); then
	cat >&2 <<-EOF
	$call_stale DEPENDENCY_ALLOWLIST entries name a method this tree now calls, so pass 2 no longer
	reports them. Delete them from DEPENDENCY_ALLOWLIST in scripts/deadcode-check.sh.
	EOF
	rc=1
fi

if (( call_violations > 0 )); then
	cat >&2 <<-EOF
	Pass 2 found methods no file calls. Pass 1 cannot see these, because the method's type satisfies a
	used interface. Delete the method, or - if a dependency calls it by name - add it to
	DEPENDENCY_ALLOWLIST with the dependency's name.
	EOF
	rc=1
fi

# ---------------------------------------------------------------------------
# Pass 3: an exported name nothing outside the file that declares it reads.
#
# Neither pass above sees these two shapes:
#
#   A  an exported package-level const or var named only by its own file. deadcode walks a call graph
#      of functions, so a value it cannot prove dead — one read out of a map literal, or one whose
#      type satisfies a used interface — reads as live, and staticcheck's U1000 reports unexported
#      names only.
#   B  an exported struct field no file ever names with a selector. A field the browser reads off a
#      JSON body or a prompt template reads by name has no selector anywhere, so nothing else
#      measures whether it still has a reader.
#
# An exported name with no reader outside its own file is a contract with no counterparty: its value
# drifts from whatever the next reader expects and nothing says so. So a new one fails the run.
#
# Declarations come from the same non-test files pass 2 reads; uses come from every Go file in scope,
# tests included, because a name a test pins is a name something depends on. Whole-line comments are
# dropped before the use scan, as in pass 2 — a comment naming a symbol is prose about it, not a read
# of it. Two gaps, and both report fewer declarations rather than more: a const or var declared as
# `var A, B = x, y` is seen only as A, and a field written on the struct's own line is not seen; gofmt
# puts one of each per line.

# Survivors: "<file>:<Name>" for a const or var, "<file>:<Type>.<Field>" for a struct field. Scoped by
# file as well as name, so excusing a `Dropped` field in backend/mcp cannot excuse a `Dropped` field in
# another package's wire type. One entry per declaration, each with the sentence naming what reads it.
#
# Every entry below is a field of a type this package encodes whole: the name reaches another program
# through its `json` tag, so no Go file ever spells it, and deleting it drops it from that program's
# answer rather than from this one's code. Each entry therefore names the program, not a caller.
#
# backend/extensions: the manifest types the browser reads, decoded from a manifest and re-encoded to
#   the browser whole.
#     StringToken.Escapes / Multiline  frontend/src/lib/syntax/spec-language.ts honours the declared
#                                      escapes and keeps only a declared multiline delimiter open.
#     UIConfig.InjectionPoints         the capabilities modal lists where a UI extension mounts
#                                      (ConfigModal/ExtensionCapabilitiesModal.svelte).
#     AgentConfig.SetupInfo            the provider card renders it as markdown (ConfigModal/AgentSection.svelte).
#     SchemaProp.Minimum / Maximum     an extension's manifest declares them —
#                                      ../MIKE-extensions/ui/stl-preview does — and frontend/src/lib/types/index.ts
#                                      carries them on SchemaProp; no screen prints a bound yet, and a
#                                      field deleted here silently discards what the author declared.
#
# backend/mcp: TestAnswer.Dropped is the count the MCP test card writes its "N tools, M dropped" line
#   from (frontend/src/lib/components/ConfigModal.svelte).
#
# backend/types: GitLogResponse.OriginTip is the commit the browser compares the local tip against
#   (frontend/src/lib/services/explorer-core.svelte.ts).
OVERBROAD_ALLOWLIST="
backend/extensions/manifest_validate.go:StringToken.Escapes
backend/extensions/manifest_validate.go:StringToken.Multiline
backend/extensions/manifest_validate.go:UIConfig.InjectionPoints
backend/extensions/manifest_validate.go:AgentConfig.SetupInfo
backend/extensions/manifest_validate.go:SchemaProp.Minimum
backend/extensions/manifest_validate.go:SchemaProp.Maximum
backend/mcp/probe.go:TestAnswer.Dropped
backend/types/git_log.go:GitLogResponse.OriginTip
"

is_overbroad_allowed() {
	local entry="$1" x
	for x in $OVERBROAD_ALLOWLIST; do
		[[ "$x" == "$entry" ]] && return 0
	done
	return 1
}

# The packages whose exported surface a program in another repository reads, so no file here can ever
# name it — the same shape as DEPENDENCY_ALLOWLIST, keyed by package because the whole type is the
# contract.
#
#   pkg/agent   the agent adapters in ../MIKE-extensions/agent/{pi,claude-code} import this package from
#               outside the module and fill SessionStatsData, whose two cache counters no code here
#               writes. The adapters are the only readers, so this is a contract across two repos.
CONTRACT_PACKAGES="
pkg/agent
"

in_contract_package() {
	local dir="$1" x
	for x in $CONTRACT_PACKAGES; do
		[[ "$dir" == "$x" ]] && return 0
	done
	return 1
}

# text/template selects a field by name in text: `{{ .Skills }}` reads the field `Skills` through
# reflection, with no selector in any Go file. prompts/ is the compiled-in prompt set and templates/
# the scaffolded-extension set. A locale pack's templates must mirror this set's control flow and
# references, which `make i18n-parity` compares, so a pack cannot be the only thing naming a field.
declare -A tmpl_selected=()
while IFS= read -r n; do
	if [[ -n "$n" ]]; then tmpl_selected["$n"]=1; fi
done < <(find prompts templates -name '*.tmpl' -print0 2>/dev/null |
	xargs -0 cat 2>/dev/null | grep -ohE '\.[A-Za-z_][A-Za-z0-9_]*' | sed 's/^\.//' | sort -u || true)

# exported_const_decls prints "file<TAB>line<TAB>name" for every exported package-level const or var.
# A declaration is package-level when `const` or `var` starts the line, so a block opened at column 0
# holds the members gofmt indents by one tab; anything deeper belongs to a function body and is not
# read.
exported_const_decls() {
	awk '
		FNR == 1 { block = 0 }
		FILENAME ~ /_test\.go$/ { next }
		/^(const|var)[ 	]*\(/ { block = 1; next }
		block && /^[ 	]*\)/ { block = 0; next }
		block {
			if (match($0, /\t[A-Za-z_][A-Za-z0-9_]*/)) {
				n = substr($0, RSTART + 1, RLENGTH - 1)
				if (n ~ /^[A-Z]/) printf "%s\t%d\t%s\n", FILENAME, FNR, n
			}
			next
		}
		/^(const|var)[ 	]+[A-Z][A-Za-z0-9_]*/ { printf "%s\t%d\t%s\n", FILENAME, FNR, $2 }
	' "$@"
}

# exported_field_decls prints "file<TAB>line<TAB>Type<TAB>Field<TAB>tag" for every exported field of a
# top-level struct. The tag travels with it because the tag, not a selector, is what tells a reader
# which program parses the field.
exported_field_decls() {
	awk '
		FNR == 1 { inst = 0; typ = "" }
		FILENAME ~ /_test\.go$/ { next }
		/^type[[:space:]]+[A-Z][A-Za-z0-9_]*[[:space:]]+struct[[:space:]]*\{/ {
			body = substr($0, 6); cut = match(body, /[[:space:]]/)
			typ = substr(body, 1, cut - 1); inst = 1; next
		}
		inst && /^\}/ { inst = 0; typ = ""; next }
		inst && /^\t[A-Z][A-Za-z0-9_]*[[:space:]]/ {
			body = substr($0, 2); cut = match(body, /[[:space:]]/)
			name = substr(body, 1, cut - 1)
			tag = ""
			if (match($0, /`[^`]*`/)) tag = substr($0, RSTART + 1, RLENGTH - 2)
			printf "%s\t%d\t%s\t%s\t%s\n", FILENAME, FNR, typ, name, tag
		}
	' "$@"
}

# Every identifier each file spells, limited to the names pass 3 declares, so one awk walk answers
# "does a file other than this one name it?" for every candidate.
declare -A name_first=() name_files=()
candidates="$(mktemp)"
trap 'rm -f "$candidates"' EXIT
exported_const_decls "${go_files[@]}" | cut -f3 | sort -u > "$candidates"
while IFS=$'\t' read -r n f; do
	if [[ -z "${name_first[$n]:-}" ]]; then
		name_first["$n"]="$f"; name_files["$n"]=1
	elif [[ "${name_first[$n]}" != "$f" && "${name_files[$n]}" -lt 2 ]]; then
		name_files["$n"]=2
	fi
done < <(awk -v want="$candidates" '
	FILENAME == want { wanted[$0] = 1; next }
	/^[[:space:]]*\/\// { next }
	{
		n = split($0, tok, /[^A-Za-z0-9_]+/)
		for (i = 1; i <= n; i++) if (tok[i] in wanted) print tok[i] "\t" FILENAME
	}' "$candidates" "${go_files[@]}" | sort -u)

# names_home reports whether every spelling of the name sits in the file that declares it.
names_home() {
	local name="$1" file="$2"
	[[ -z "${name_first[$name]:-}" ]] && return 0
	[[ "${name_files[$name]}" -gt 1 ]] && return 1
	[[ "${name_first[$name]}" == "$file" ]]
}

ob_decls=0
ob_hits=0
ob_violations=0
ob_stale=0
declare -A ob_used=()

while IFS=$'\t' read -r file line name; do
	[[ -z "$file" ]] && continue
	ob_decls=$((ob_decls + 1))
	names_home "$name" "$file" || continue
	ob_hits=$((ob_hits + 1))
	entry="$file:$name"

	if is_overbroad_allowed "$entry"; then
		ob_used["$entry"]=1
		printf '  ok   %-52s %s (allowlisted — the reader is named beside the entry)\n' "$file" "$name"
		continue
	fi

	printf '  DEAD %-52s %s\n' "$file" "$name"
	ob_violations=$((ob_violations + 1))
done < <(exported_const_decls "${go_files[@]}")

field_decls=0
field_hits=0
field_violations=0
declare -A field_used=()

while IFS=$'\t' read -r file line typ name tag; do
	[[ -z "$file" || -z "$typ" || -z "$name" ]] && continue
	field_decls=$((field_decls + 1))
	# A selector anywhere, or the name spelled in a prompt template, is a read of the field.
	[[ -n "${selected[$name]:-}" ]] && continue
	[[ -n "${tmpl_selected[$name]:-}" ]] && continue
	field_hits=$((field_hits + 1))

	if in_contract_package "$(dirname "$file")"; then
		printf '  ok   %-52s %s.%s (a program in another repository reads it)\n' "$file" "$typ" "$name"
		continue
	fi

	entry="$file:$typ.$name"
	if is_overbroad_allowed "$entry"; then
		field_used["$entry"]=1
		printf '  ok   %-52s %s.%s (allowlisted — the reader is named beside the entry; tag %s)\n' \
			"$file" "$typ" "$name" "$tag"
		continue
	fi

	printf '  DEAD %-52s %s.%s  %s\n' "$file" "$typ" "$name" "$tag"
	field_violations=$((field_violations + 1))
done < <(exported_field_decls "${go_files[@]}")

# The other direction, as in the two passes above: an entry for a declaration that is no longer a hit
# guards nothing, and it keeps "explaining" a name a later edit makes real again.
for entry in $OVERBROAD_ALLOWLIST; do
	[[ -n "${ob_used[$entry]:-}" || -n "${field_used[$entry]:-}" ]] && continue
	printf '  STALE %-52s nothing reports it; delete the entry and its reason\n' "$entry"
	ob_stale=$((ob_stale + 1))
done

printf 'over-broad pass: %d consts/vars + %d fields read, %d named only at home, %d unexplained, %d stale allowlist entries\n' \
	"$ob_decls" "$field_decls" "$((ob_hits + field_hits))" "$((ob_violations + field_violations))" \
	"$ob_stale"

if (( ob_stale > 0 )); then
	cat >&2 <<-EOF
	$ob_stale OVERBROAD_ALLOWLIST entries match no declaration this pass reports.
	Delete them from OVERBROAD_ALLOWLIST in scripts/deadcode-check.sh, with their reason.
	EOF
	rc=1
fi

if (( ob_violations + field_violations > 0 )); then
	cat >&2 <<-EOF
	Pass 3 found exported declarations no file outside their own reads: consts and vars nothing but
	their own file names, and struct fields no selector and no prompt template ever spells.
	Unexport or delete the declaration. Where a reader really exists — a JSON body another program
	parses, a value the operator's configuration names — add "<file>:<Name>" or
	"<file>:<Type>.<Field>" to OVERBROAD_ALLOWLIST with the sentence naming that reader.
	EOF
	rc=1
fi

exit $rc
