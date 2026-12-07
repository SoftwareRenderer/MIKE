#!/usr/bin/env python3
"""Self-test for copy-literals.py.

A gate that says "no test asserts the words the catalog owns" is worth nothing if it quietly stops
seeing them, so every decision it makes is pinned here in both directions: the copy that must be
reported, and the lookalike that must not be.

Usage (from frontend/):   python3 copy-literals_test.py
"""
import importlib.util
import os
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
_spec = importlib.util.spec_from_file_location('copyliterals', os.path.join(HERE, 'copy-literals.py'))
assert _spec is not None and _spec.loader is not None, 'copy-literals.py must sit beside this test'
cl = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(cl)

# A catalog small enough to reason about, shaped like the real one: a flat value, a `{placeholder}`
# value, a plural table, a value that is almost all placeholder, and a long sentence a fragment can be
# lifted out of.
CATALOG = """
const catalog = {
    'test.hello': 'Hello there, operator',
    'test.long': 'The server is restarting, so reload this page once it answers again',
    'test.count': '{count} branches are checked out elsewhere',
    'test.plural': { one: '{count} file', other: '{count} files' },
    'test.movement': '{from} → {to}',
    'test.more': '{count} more',
    'test.error': 'Failed to delete task: {error}',
};
"""
catalog = cl.Catalog(cl.catalog_entries(CATALOG))

cases_run = 0
failures = []


def expect(name, condition):
    global cases_run
    cases_run += 1
    if not condition:
        failures.append(name)


def hits(body):
    """The literals `body` asserts, read as a unit test."""
    with tempfile.TemporaryDirectory() as d:
        p = os.path.join(d, 'Thing.unit.ts')
        with open(p, 'w') as fh:
            fh.write(body)
        return [lit for _line, lit, _key, _value in cl.scan(catalog, cl.Path(p))]


def self_comparisons(body):
    """The expressions `body` compares with themselves, read as a unit test."""
    with tempfile.TemporaryDirectory() as d:
        p = os.path.join(d, 'Thing.unit.ts')
        with open(p, 'w') as fh:
            fh.write(body)
        return [expr for _line, expr in cl.scan_tautologies(cl.Path(p))]


def asserts(body, literal):
    """The one claim form: this file must be reported for this literal."""
    expect(f'must flag {literal!r} — {body.strip()[:56]}', literal in hits(body))


def ignores(body, why):
    expect(f'must ignore ({why}) — {body.strip()[:56]}', hits(body) == [])


def tautological(body, why):
    expect(f'must flag a self-comparison ({why}) — {body.strip()[:56]}', self_comparisons(body) != [])


def not_tautological(body, why):
    expect(f'must ignore ({why}) — {body.strip()[:56]}', self_comparisons(body) == [])


# ── Rule 1: an expectation that IS catalog copy ──────────────────────────────────────────────
asserts("expect(row.textContent).toBe('Hello there, operator');", 'Hello there, operator')
asserts("expect(chip.title).toContain('Hello there, operator');", 'Hello there, operator')
asserts("expect(el.getAttribute('aria-label')).toBe('Hello there, operator');", 'Hello there, operator')
asserts("expect(container.textContent).not.toContain('Hello there, operator');",
        'Hello there, operator')  # an absence asserted in the catalog's own words is still copy
ignores("expect(row.textContent).toBe('Hello there, nobody');", 'a sentence the catalog does not own')
# The matcher may sit on the next line: a formatter breaks a long assertion there, and a gate that
# only reads a one-line chain would pass whatever the break hid.
asserts("expect(row.textContent)\n    .toBe('Hello there, operator');", 'Hello there, operator')
asserts("expect(row.textContent).not\n    .toContain('Hello there, operator');", 'Hello there, operator')

# A `{placeholder}` value, resolved: the number stands where `{count}` was.
asserts("expect(note.textContent).toBe('168 branches are checked out elsewhere');",
        '168 branches are checked out elsewhere')
ignores("expect(note.textContent).toBe('168 branches are parked elsewhere');", 'a near miss')

# A plural arm.
asserts("expect(header.textContent).toBe('3 files');", '3 files')
ignores("expect(header.textContent).toBe('no files at all');", 'a sentence that merely ends in "files"')

# ── MIN_SCAFFOLD: a value that is almost all placeholder would match anything ───────────────
ignores("expect(label).toBe('/root/.pi/agent → /srv/app');",
        'a path matched only by the placeholder scaffolding of "{from} → {to}"')
asserts("expect(label).toBe('{from} → {to}');", '{from} → {to}')  # an exact hit is never filtered

# ── Rule 2: a prose run lifted out of a catalog value ────────────────────────────────────────
asserts("expect(banner.textContent).toContain('reload this page once it answers');",
        'reload this page once it answers')
ignores("expect(banner.textContent).toContain('server');", 'one word, below the prose floor')
ignores("expect(banner.textContent).toContain('Hello there, {operator}');",
        'a literal still carrying a placeholder')

# ── MAX_FILL: a placeholder stretched over a sentence is not a filled placeholder ────────────
# `'{count} more'` is otherwise "any text ending in ' more'", which is how an escaped-HTML fixture
# got reported. The bound has to stay generous enough for the fills a value actually takes.
asserts("expect(row.textContent).toBe('5 more');", '5 more')
ignores("expect(escaped).toBe('&lt;img src=x onerror=&quot;alert(&#39;1&#39;)&quot;&gt; &amp; more');",
        'a fixture that only happens to end in " more"')
asserts("expect(note.textContent).toBe('Failed to delete task: EACCES: permission denied');",
        'Failed to delete task: EACCES: permission denied')  # a short error filling {error}

# ── Only the expected side is read ───────────────────────────────────────────────────────────
ignores("const b = footerButton(container, 'Hello there, operator'); expect(b).toBeTruthy();",
        'a locator reaching a control by its rendered name')
ignores("expect(container.querySelector('[aria-label=\"Hello there, operator\"]')).toBeTruthy();",
        'a selector naming the rendered name')

# ── `t()` is the fix, so its call and its placeholder inputs are not copy ───────────────────
ignores("expect(el.textContent).toBe(t('test.hello'));", 'an expectation built from the key')
ignores("expect(el.textContent).toBe(t('test.count', { count: 168 }));", 'a key plus its placeholders')
ignores("expect(el.textContent).toBe(t('x', { label: 'Hello there, operator' }));",
        'a placeholder value handed to t()')
asserts("expect(el.textContent).toBe(t('x') + 'Hello there, operator');",
        'Hello there, operator')  # copy spliced beside a t() call is still asserted

# ── A template literal interpolating is the test's own code ─────────────────────────────────
ignores("expect(tick.title).toBe(`Held ${given.memory_peak_mb} MB at peak`);",
        'an interpolating template literal, whose braces are not placeholders')

# ── Rule 3: an expectation that compares a translation with itself ──────────────────────────
tautological("expect(t('test.hello')).toBe(t('test.hello'));",
             'the residue of deleting the wording on both sides')
tautological("expect(t('test.count', { count: 2 })).toBe(t('test.count', { count: 2 }));",
             'a call with identical arguments')
tautological("expect(t('test.count', {count: 2}))\n    .toBe(t('test.count', { count: 2 }));",
             'the same call spelled with different spacing and line breaks')
tautological("expect(t('test.plural', { count: n })).toEqual(t('test.plural', { count: n }));",
             'a count held in a variable')
not_tautological("expect(t('test.plural', { count: 1 })).not.toBe(t('test.plural', { count: 2 }));",
                 'the two arms of one table, which is a claim')
not_tautological("expect(t('test.plural', { count: 1 })).toBe(table.one.replace('{count}', '1'));",
                 'a rendering derived from the catalog data')
not_tautological("expect(t('test.hello')).toBe(en['test.hello']);",
                 'a key read through t() and straight from the catalog')
not_tautological("expect(t('test.hello')).not.toBe(t('test.hello'));",
                 'a negated self-comparison, which is red rather than vacuous')
not_tautological("expect(store.get('test.hello')).toBe(store.get('test.hello'));",
                 'a self-comparison with no translation in it — another bug, another gate')

# ── The spec-side catalog reader is a key reference, like `t()` ─────────────────────────────
ignores("expect(note.textContent).toBe(enText('test.hello'));",
        'a catalog value named by key through the spec-side reader')
ignores("expect(note.textContent).toBe(enText('test.hello', { count: 3 }));",
        'and its placeholder values are inputs too')
tautological("expect(enText('test.hello')).toBe(enText('test.hello'));",
             'a self-comparison read through the spec-side reader')

# ── Scope: only test files are scanned, and the parser reads what it claims to ──────────────
expect('is_test accepts a unit file', cl.is_test(cl.Path('src/lib/a.unit.ts')))
expect('is_test accepts a __tests__ file', cl.is_test(cl.Path('src/lib/__tests__/a.svelte.ts')))
expect('is_test accepts an e2e spec', cl.is_test(cl.Path('tests/e2e/board.spec.ts')))
expect('is_test rejects the spec harness', not cl.is_test(cl.Path('tests/e2e/helpers.ts')))
expect('is_test rejects core source', not cl.is_test(cl.Path('src/lib/components/Thing.svelte')))
expect('a flat value is parsed', catalog.exact.get('Hello there, operator') == ['test.hello'])
expect('a plural table folds into its base key',
       [k for k, _v in catalog.entries if k == 'test.plural'] == ['test.plural', 'test.plural'])
expect('an empty catalog parses to nothing', cl.catalog_entries('const catalog = {};') == [])
expect('a comment is not copy',
       [v for _k, v in cl.catalog_entries("// 'Hello there, operator'\nconst c = { 'a.b': 'Real value' };\n")]
       == ['Real value'])
expect('a URL inside a string is not eaten by the comment stripper',
       cl.strip_comments("const a = 'https://example.com/y'; // gone").startswith("const a = 'https://example.com/y';"))

if failures:
    print(f'\n{len(failures)} of {cases_run} cases FAILED:')
    for line in failures:
        print('  ' + line)
    raise SystemExit(1)
print(f'copy-literals_test: ok — {cases_run} cases')
