#!/usr/bin/env python3
"""Report, and never gate, the count each Svelte-5 idiom is measured by.

These are the counts the idiom rules in `AGENTS.md → Frontend` are measured by, so a reader on another
machine can re-run the measurement instead of trusting a figure quoted in a review. The classifier
is a tokenizer and not a regex, for two reasons a regex gets wrong: a `return` inside a nested
function is not the effect's cleanup, and an apostrophe in markup text ("the file's path") is not the
start of a string. Markup is therefore masked for comments only, and code is masked for strings,
template literals and comments.
"""

import os
import re
import sys

SRC = os.path.join(os.path.dirname(os.path.abspath(__file__)), 'src')

SCRIPT_OR_STYLE = re.compile(r'(<(script|style)\b[^>]*>)(.*?)(</\2>)', re.DOTALL | re.IGNORECASE)


def _blank(out, a, b):
    for k in range(a, min(b, len(out))):
        if out[k] != '\n':
            out[k] = ' '


def mask_code(text):
    """`text` with every string, template literal and comment blanked to spaces, same length."""
    out = list(text)
    i, n = 0, len(text)
    while i < n:
        c = text[i]
        if c == '/' and text[i + 1:i + 2] == '/':
            j = text.find('\n', i)
            j = n if j < 0 else j
            _blank(out, i, j)
            i = j
        elif c == '/' and text[i + 1:i + 2] == '*':
            j = text.find('*/', i + 2)
            j = n if j < 0 else j + 2
            _blank(out, i, j)
            i = j
        elif c in '"\'':
            j = i + 1
            while j < n:
                if text[j] == '\\':
                    j += 2
                    continue
                if text[j] == c:
                    j += 1
                    break
                j += 1
            _blank(out, i, j)
            i = j
        elif c == '`':
            j, depth = i + 1, 0
            while j < n:
                if text[j] == '\\':
                    j += 2
                    continue
                if text[j] == '`' and depth == 0:
                    j += 1
                    break
                if text[j:j + 2] == '${' and depth == 0:
                    depth, j = 1, j + 2
                    continue
                if depth:
                    if text[j] == '{':
                        depth += 1
                    elif text[j] == '}':
                        depth -= 1
                j += 1
            _blank(out, i, j)
            i = j
        else:
            i += 1
    return ''.join(out)


def mask_markup(text):
    """`text` with every HTML comment blanked. Quotes are left alone: markup text is full of
    apostrophes, and treating one as a string opener hides the rest of the file."""
    out = list(text)
    for m in re.finditer(r'<!--.*?-->', text, re.DOTALL):
        _blank(out, m.start(), m.end())
    return ''.join(out)


def masked(src, path):
    """The file with the regions no measurement may match on turned into spaces."""
    if not path.endswith('.svelte'):
        return mask_code(src)
    out, at = [], 0
    for m in SCRIPT_OR_STYLE.finditer(src):
        out.append(mask_markup(src[at:m.start()]))
        body = m.group(3)
        out.append(m.group(1))
        out.append(mask_code(body) if m.group(2).lower() == 'script' else body)
        out.append(m.group(4))
        at = m.end()
    out.append(mask_markup(src[at:]))
    return ''.join(out)


def close_brace(src, at):
    depth, i = 0, at
    while i < len(src):
        if src[i] == '{':
            depth += 1
        elif src[i] == '}':
            depth -= 1
            if depth == 0:
                return i
        i += 1
    return -1


def effect_bodies(masked_src):
    """The brace span of every `$effect( … ) { … }` block."""
    for m in re.finditer(r'(?<![\w$.])\$effect\b(?![-\w$])', masked_src):
        i, depth = m.end(), 0
        while i < len(masked_src):
            c = masked_src[i]
            if c == '(':
                depth += 1
            elif c == ')':
                if depth == 0:
                    break
                depth -= 1
            elif c == '{' and depth <= 1:
                end = close_brace(masked_src, i)
                if end > 0:
                    yield i, end
                break
            i += 1


def returns_a_function(masked_src, start, end):
    """Does the block itself `return` a function — the shape of an effect's cleanup, and of an
    attachment factory returning its attachment."""
    i, depth = start + 1, 0
    while i < end:
        c = masked_src[i]
        if c == '{':
            depth += 1
        elif c == '}':
            depth -= 1
        elif depth == 0 and masked_src.startswith('return', i) \
                and (i == start + 1 or masked_src[i - 1] in ' \t\n;'):
            j = i + 6
            while j < len(masked_src) and masked_src[j] in ' \t\n':
                j += 1
            rest = masked_src[j:j + 40]
            if rest.startswith('function') or rest.startswith('(') \
                    or re.match(r'[A-Za-z_$][\w$]*\s*=>', rest):
                return True
        i += 1
    return False


def files():
    for root, _, names in os.walk(SRC):
        for name in sorted(names):
            if name.endswith(('.svelte', '.ts')):
                yield os.path.join(root, name)


MEASURES = ('cleanup $effect', 'plain $effect', 'use: action', '$state.raw',
            'SvelteMap/SvelteSet', '$state(new Map/Set)', 'class={template literal}')

PATTERNS = {
    'use: action': r'(?<![\w$:])use:[a-zA-Z_$]',
    'class={template literal}': r'class=\{\s*`',
    '$state.raw': r'(?<![\w$.])\$state\.raw\b',
    'SvelteMap/SvelteSet': r'\bnew Svelte(?:Map|Set)\b',
    '$state(new Map/Set)': r'\$state\(\s*new (?:Map|Set)',
}


def main():
    counts = dict.fromkeys(MEASURES, 0)
    counts['files'] = 0
    where = {}

    def note(rel, key, hits):
        counts[key] += hits
        where.setdefault(rel, dict.fromkeys(MEASURES, 0))[key] += hits

    for path in files():
        src = open(path, encoding='utf-8').read()
        masked_src = masked(src, path)
        rel = os.path.relpath(path, SRC)
        counts['files'] += 1
        for start, end in effect_bodies(masked_src):
            note(rel, 'cleanup $effect' if returns_a_function(masked_src, start, end)
                 else 'plain $effect', 1)
        for key in MEASURES:
            if key.endswith('$effect'):
                continue
            hits = len(re.findall(PATTERNS[key], masked_src))
            if hits:
                note(rel, key, hits)

    print('----')
    for key in MEASURES:
        print(f'{counts[key]:>6}  {key}')
    print(f'{counts["files"]:>6}  files scanned under src/')
    print()
    for rel in sorted(where, key=lambda f: (-where[f]['cleanup $effect'], -where[f]['plain $effect'], f)):
        print('  ' + ' '.join(f'{k}={v}' for k, v in where[rel].items() if v) + f'  {rel}')
    print()
    print("reported, not gated — whether a count is right turns on what each resource belongs to, a reader's judgement about the file named beside it, not this script's.")
    return 0


if __name__ == '__main__':
    sys.exit(main())
