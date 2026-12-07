#!/usr/bin/env python3
"""No test asserts the words the catalog owns.

`en.ts` is data: a rewording is an edit to one file, not a change to behaviour, so a test that
names an English sentence in its expectation is a copy of the catalog that has to be edited every
time the catalog is edited. Every failure this class produced said the same thing — the app is
fine, the string got shorter. A test may name a catalog **key** (`t('app.login.signIn')`), which
says *which text feeds this control* and survives any rewording; it must not name the **text**.

    cd frontend && python3 copy-literals.py        # exit 0 = clean, 1 = violations listed
    cd frontend && python3 copy-literals.py --keys # ...and name the key each hit comes from

Three rules, one per shape the class takes:

  1. an expectation IS catalog copy — the expected value resolves, placeholders and all, to a
     catalog value. `'168 branches are checked out elsewhere'` is
     `'{count} branches are checked out elsewhere'`.
  2. an expectation CONTAINS catalog copy — a long prose run lifted out of a catalog value, which
     is how `toContain` pins half a sentence. A length floor and a space are required, so a short
     label that happens to also be a catalog value (`'Save'` used as a fixture name) is not
     mistaken for a lifted sentence.
  3. an expectation is a SELF-COMPARISON of a translation — `expect(t('a.b')).toBe(t('a.b'))`. This is
     what rule 1's own fix leaves behind when no structural claim sat under the wording: both sides
     call `t()` with the same arguments, so nothing can fail. The copy rules cannot see it, because a
     `t()` call is masked on purpose, so the file stays green while holding no claim at all. The test
     is what has to go, not the literal — there was no behaviour under the words.

Only the *expected* side of an assertion is read for copy. The received side, and every selector and
`footerButton(container, 'Remove')`-style locator, are untouched: reaching a control by its
rendered name is a technique, not a claim about wording. `aria-label` and `title` are read on the
expected side like any other value — they are catalog text too.

Scope is test files: `*.unit.ts`, `*.unit.svelte.ts`, anything under a `__tests__/` directory, and the
Playwright specs `tests/e2e/*.spec.ts` — a spec holds more of this copy than a unit file did, because it
reaches a control by its rendered name and then, too often, asserted that name back. An e2e spec has no
`t()` to name a key with (the runtime is a Svelte module the Playwright process cannot load), so it names
one through `enText('a.b')` from `tests/e2e/helpers.ts`, which is masked exactly as `t()` is. Core is
covered by the stricter claim in `i18n-gate.py`, which forbids translated strings in core at all.
"""

import re
import sys
from pathlib import Path

FRONTEND = Path(__file__).parent
SRC = FRONTEND / "src"
TESTS = FRONTEND / "tests"
CATALOG = SRC / "lib" / "i18n" / "en.ts"

PLURAL_ARMS = ("zero", "one", "two", "few", "many", "other")

# A `{name}` placeholder, as `t()` fills it in.
PLACEHOLDER = re.compile(r"\{[^{}]*\}")

STRING_IN_LINE = re.compile(r"""(?P<q>['"`])(?P<v>(?:\\.|(?!(?P=q)).)*)(?P=q)""")

# The matchers whose argument is an expectation. `toBeTruthy`, `toHaveLength` and friends take no
# expected value, so they cannot name copy.
MATCHERS = (
    "toBe", "toEqual", "toStrictEqual", "toContain", "toContainEqual", "toMatch",
    "toThrow", "toThrowError", "toHaveProperty", "toMatchObject",
)
CHAIN = re.compile(r"\s*(?P<op>\.not(?=\s*\.)|\.(?:" + "|".join(sorted(set(MATCHERS))) + r")\s*\()")

STRAY_ESCAPES = (("\\n", "\n"), ("\\t", "\t"), ("\\r", "\r"))


def unescape(text: str) -> str:
    """Resolve the escapes a catalog value or a test literal actually uses."""
    for a, b in STRAY_ESCAPES:
        text = text.replace(a, b)
    return re.sub(r"\\(.)", r"\1", text)


def strip_comments(body: str) -> str:
    """Blank out comments, keeping newlines and the offsets of every string."""
    out = []
    i, n = 0, len(body)
    while i < n:
        two = body[i:i + 2]
        if two == "//":
            j = body.find("\n", i)
            j = n if j < 0 else j
            out.append(" " * (j - i))
            i = j
        elif two == "/*":
            j = body.find("*/", i + 2)
            j = n if j < 0 else j + 2
            out.append("".join(c if c == "\n" else " " for c in body[i:j]))
            i = j
        elif body[i] in "'\"`":
            j = skip_string(body, i)
            out.append(body[i:j])
            i = j
        else:
            out.append(body[i])
            i += 1
    return "".join(out)


def catalog_entries(body: str) -> list[tuple[str, str]]:
    """`(key, value)` for every string the catalog owns, plural arms folded into their base key.

    Walked rather than line-matched: a key is a quoted token followed by `:` outside any string,
    which is the one shape that cannot be confused with a value, and the brace stack is what tells
    a plural arm (`one: …`, unquoted, one level down) from a top-level key.
    """
    code = strip_comments(body)
    entries: list[tuple[str, str]] = []
    stack: list[str] = []
    i, n = 0, len(code)
    while i < n:
        c = code[i]
        if c.isalpha() or c == "_":
            j = i
            while j < n and (code[j].isalnum() or code[j] in "_$"):
                j += 1
            token = code[i:j]
            k = j
            while k < n and code[k] in " \t":
                k += 1
            if k < n and code[k] == ":" and token in PLURAL_ARMS and stack:
                m = k + 1
                while m < n and code[m] in " \t\r\n":
                    m += 1
                if m < n and code[m] in "'\"`":
                    end = skip_string(code, m)
                    entries.append((stack[-1], unescape(code[m + 1:end - 1])))
                    i = end
                    continue
            i = j
            continue
        if c in "'\"`":
            j = skip_string(code, i)
            token = code[i + 1:j - 1]
            k = j
            while k < n and code[k] in " \t":
                k += 1
            value_at = None
            if k < n and code[k] == ":":
                m = k + 1
                while m < n and code[m] in " \t\r\n":
                    m += 1
                if m < n and code[m] == "{":
                    stack.append(token)
                    i = m + 1
                    continue
                if m < n and code[m] in "'\"`":
                    value_at = m
            if value_at is not None:
                end = skip_string(code, value_at)
                key = stack[-1] if (stack and token in PLURAL_ARMS) else token
                entries.append((key, unescape(code[value_at + 1:end - 1])))
                i = end
                continue
            i = j
            continue
        if c == "}" and stack:
            stack.pop()
        i += 1
    return entries


def wildcarded(value: str, max_fill: int) -> re.Pattern:
    """A matcher for a value whose `{placeholders}` may have been filled in by `t()`.

    Each gap is bounded by `max_fill`: see `Catalog.MAX_FILL`.
    """
    parts, last = [], 0
    for m in PLACEHOLDER.finditer(value):
        parts.append(re.escape(value[last:m.start()]))
        last = m.end()
    parts.append(re.escape(value[last:]))
    gap = f"[\\s\\S]{{0,{max_fill}}}?"
    return re.compile(gap.join(parts))


def scaffold(value: str) -> str:
    """What a value says with every `{placeholder}` struck out and the spaces gone."""
    return re.sub(r"\s+", "", PLACEHOLDER.sub("", value))


class Catalog:
    """The catalog as data the two copy rules can ask questions of."""

    # How much non-placeholder text a value must hold before a wildcard match on it is trusted. A value
    # that is almost all placeholder — `'{from} → {to}'` — is matched by any string containing ` → `, so
    # trusting that would call unrelated text catalog copy. Exact matches are never subject to this.
    MIN_SCAFFOLD = 3

    # How far one `{placeholder}` may be stretched and still be believed to be a filled placeholder.
    # Without a bound, `'{count} more'` is a pattern that ends in " more" and matches any prose run that
    # happens to finish that way — an escaped-HTML fixture was reported as catalog copy for that reason.
    # A fill is a number, a name, or a short error; a gap of sentences is the test's own text.
    MAX_FILL = 40

    def __init__(self, entries: list[tuple[str, str]]):
        self.entries = [(k, v) for k, v in entries if len(v) >= 3]
        self.exact: dict[str, list[str]] = {}
        for key, value in self.entries:
            self.exact.setdefault(value, []).append(key)
        self.patterns = [(k, v, wildcarded(v, self.MAX_FILL)) for k, v in self.entries
                         if len(scaffold(v)) >= self.MIN_SCAFFOLD]
        self.stripped = [(k, v, PLACEHOLDER.sub(" ", v)) for k, v in self.entries
                         if len(scaffold(v)) >= self.MIN_SCAFFOLD]

    def is_copy(self, literal: str) -> tuple[str, str] | None:
        """Rule 1: the literal resolves to one of the catalog's values."""
        if literal in self.exact:
            return self.exact[literal][0], literal
        for key, value, pattern in self.patterns:
            if pattern.fullmatch(literal):
                return key, value
        return None

    def contains_copy(self, literal: str) -> tuple[str, str] | None:
        """Rule 2: the literal is a prose run taken out of one of the catalog's values."""
        if len(literal) < 16 or " " not in literal or PLACEHOLDER.search(literal):
            return None
        for key, value, text in self.stripped:
            if literal in text:
                return key, value
        return None

    def check(self, literal: str) -> tuple[str, str] | None:
        return self.is_copy(literal) or self.contains_copy(literal)


def skip_string(text: str, i: int) -> int:
    """Index just past the string that opens at `i`."""
    q = text[i]
    j, n = i + 1, len(text)
    while j < n:
        if text[j] == "\\":
            j += 2
            continue
        if text[j] == q:
            return j + 1
        j += 1
    return n


def match_paren(text: str, open_at: int) -> int:
    """Index just past the `)` closing the `(` at `open_at`, skipping strings."""
    depth, i, n = 0, open_at, len(text)
    while i < n:
        c = text[i]
        if c in "'\"`":
            i = skip_string(text, i)
            continue
        if c == "(":
            depth += 1
        elif c == ")":
            depth -= 1
            if depth == 0:
                return i + 1
        i += 1
    return n


def expectations(code: str):
    """Yield (offset, received, expected, negated) for every assertion whose expectation can hold text."""
    i = 0
    while True:
        i = code.find("expect(", i)
        if i < 0:
            return
        open_at = code.index("(", i)
        end = match_paren(code, open_at)
        received = code[open_at + 1:end - 1]
        j = end
        negated = False
        while True:
            chain = CHAIN.match(code, j)
            if not chain:
                break
            if chain.group("op").startswith(".not"):
                negated = True
                j = chain.end()
                continue
            arg_open = code.rindex("(", chain.start(), chain.end())
            arg_end = match_paren(code, arg_open)
            yield i, received, code[arg_open + 1:arg_end - 1], negated
            negated = False
            j = arg_end
        i = end


def literals_in(argument: str):
    """The string literals inside an expectation argument, comments and `t()` calls already gone.

    A template literal that interpolates is skipped: its braces belong to the test's own code, and a
    scanner that cannot see the `$` before `{given.peak}` reads it as a catalog placeholder.
    """
    for m in STRING_IN_LINE.finditer(mask_translations(argument)):
        if m.group("q") == "`" and "${" in m.group("v"):
            continue
        yield unescape(m.group("v"))


TRANSLATION_CALL = re.compile(r"(?<![A-Za-z0-9_$.])(?:t|enText)\s*\(")


def mask_translations(argument: str) -> str:
    """Blank every `t(...)` or `enText(...)` call in an expectation argument.

    The words a test composes *out of* the catalog are its expectation, so a translation call and the
    placeholder values it is handed are inputs, not asserted copy — `toBe(t('a.b', { label: 'Save' }))`
    names a key and a value the component was given. What the gate reads is the rest of the argument.
    """
    chars = list(argument)
    i = 0
    while True:
        m = TRANSLATION_CALL.search(argument, i)
        if not m:
            return "".join(chars)
        end = match_paren(argument, argument.index("(", m.start()))
        for k in range(m.start(), end):
            chars[k] = " "
        i = end


def collapse(text: str) -> str:
    """An expression with every space gone, so two spellings of one call compare equal."""
    return re.sub(r"\s+", "", text)


def is_test(rel: Path) -> bool:
    parts = rel.parts
    name = rel.name
    if "e2e" in parts and name.endswith(".spec.ts"):
        return True
    return "__tests__" in parts or name.endswith(".unit.ts") or name.endswith(".unit.svelte.ts")


def scan(catalog: Catalog, path: Path) -> list[tuple[int, str, str, str]]:
    """(line, literal, catalog key, catalog value) for every piece of catalog copy this test asserts."""
    code = strip_comments(path.read_text(encoding="utf-8"))
    hits = []
    for offset, _received, argument, _negated in expectations(code):
        for literal in literals_in(argument):
            hit = catalog.check(literal)
            if hit:
                hits.append((code.count("\n", 0, offset) + 1, literal, hit[0], hit[1]))
    return hits


def scan_tautologies(path: Path) -> list[tuple[int, str]]:
    """(line, expression) for an assertion that compares a `t()` call with the same call.

    Scoped to a translation on both sides: a self-comparison with no `t()` in it is a different bug,
    and this suite holds none, so widening it would only teach the gate to shout at unrelated code. A
    negated self-comparison is left alone — it is red rather than vacuous, so the run reports it.
    """
    code = strip_comments(path.read_text(encoding="utf-8"))
    hits = []
    for offset, received, expected, negated in expectations(code):
        if negated or not TRANSLATION_CALL.search(received):
            continue
        shape = collapse(received)
        if shape and shape == collapse(expected):
            hits.append((code.count("\n", 0, offset) + 1, received.strip()))
    return hits


def main(argv: list[str]) -> int:
    if not CATALOG.exists():
        print(f"copy-literals: no catalog at {CATALOG}")
        return 1
    catalog = Catalog(catalog_entries(CATALOG.read_text(encoding="utf-8")))
    if not catalog.entries:
        print("copy-literals: parsed zero catalog values — the gate would pass everything")
        return 1

    show_keys = "--keys" in argv
    total = 0
    for path in sorted(p for root in (SRC, TESTS) for p in root.rglob("*")):
        if not path.is_file() or path.suffix not in (".ts", ".svelte.ts", ".svelte", ".js"):
            continue
        rel = path.relative_to(FRONTEND)
        if not is_test(rel):
            continue
        for line, literal, key, value in scan(catalog, path):
            total += 1
            shown = literal if len(literal) <= 68 else literal[:65] + "…"
            print(f"{rel}:{line}: asserts catalog copy {shown!r}")
            print(f"    {key}" + (f"  →  {value}" if not show_keys else "")[:120])
        for line, expression in scan_tautologies(path):
            total += 1
            shown = expression if len(expression) <= 68 else expression[:65] + "…"
            print(f"{rel}:{line}: asserts nothing — {shown} is compared with itself")
            print("    no claim sits under it: delete the assertion, or the test if that is the test")

    if total:
        print(f"\ncopy-literals: {total} expectation(s) name text the catalog owns, or compare a "
              f"translation with itself.")
        print("Name the key (`t('a.b.c')`) or the structure instead; `docs/testing.md` owns the rule.")
        return 1
    print("copy-literals: ok — no test asserts the words the catalog owns, and none compares a "
          "translation with itself")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
