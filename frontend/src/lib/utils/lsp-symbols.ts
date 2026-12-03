import type { LSPClient } from '@codemirror/lsp-client';

import { t } from '$lib/i18n';
/** LSPSymbol is the symbol format the symbols panel and sticky scroll draw. */
export interface LSPSymbol {
    name: string;
    kind: string;
    line: number;
    endLine: number;
    indent: number;
    children?: LSPSymbol[];
    containerName?: string; // parent symbol name (SymbolInformation)
}

/**
 * KIND_MAP turns an LSP `SymbolKind` number into the kind string this file's
 * callers match on.
 */
const KIND_MAP: Record<number, string> = {
    1: 'file',       // File
    2: 'module',     // Module
    3: 'namespace',  // Namespace
    4: 'package',    // Package
    5: 'class',      // Class
    6: 'method',     // Method
    7: 'property',   // Property
    8: 'field',      // Field
    9: 'constructor',// Constructor
    10: 'enum',      // Enum
    11: 'interface', // Interface
    12: 'function',  // Function
    13: 'variable',  // Variable (legacy, was Constant)
    14: 'constant',  // Constant
    15: 'string',    // String
    16: 'number',    // Number
    17: 'boolean',   // Boolean
    18: 'array',     // Array
    19: 'object',    // Object
    20: 'key',       // Key
    21: 'null',      // Null
    22: 'enumMember',// EnumMember
    23: 'struct',    // Struct
    24: 'event',     // Event
    25: 'operator',  // Operator
    26: 'typeParameter', // TypeParameter
};

/**
 * convertSymbol reads one LSP DocumentSymbol or SymbolInformation. A
 * DocumentSymbol nests its children and carries `selectionRange` and `range`; a
 * SymbolInformation stays flat and carries `location`. Both line numbers come
 * back 1-based, which is what the editor reads.
 */
function convertSymbol(sym: any, depth: number = 0): LSPSymbol {
    const isDocumentSymbol = sym.selectionRange !== undefined;

    let line: number, endLine: number;
    if (isDocumentSymbol) {
        line = sym.selectionRange.start.line + 1;
        endLine = sym.range.end.line + 1;
    } else {
        line = sym.location.range.start.line + 1;
        endLine = sym.location.range.end.line + 1;
    }
    const kind = KIND_MAP[sym.kind] || 'variable';

    return {
        name: sym.name,
        kind,
        line,
        endLine,
        indent: depth,
        containerName: sym.containerName || undefined, // SymbolInformation has containerName
        children: sym.children?.map((child: any) => convertSymbol(child, depth + 1)),
    };
}

/** flattenSymbols walks a nested symbol tree into a flat list. */
export function flattenSymbols(symbols: LSPSymbol[]): LSPSymbol[] {
    const result: LSPSymbol[] = [];
    function walk(syms: LSPSymbol[]) {
        for (const sym of syms) {
            result.push(sym);
            if (sym.children?.length) {
                walk(sym.children);
            }
        }
    }
    walk(symbols);
    return result;
}

/**
 * buildTree nests flat symbols by range containment: when one symbol's range
 * fully contains another's, the contained symbol is its child.
 */
function buildTree(flat: LSPSymbol[]): LSPSymbol[] {
    const sorted = [...flat].sort((a, b) => a.line - b.line);
    const root: LSPSymbol = { name: '__root__', kind: 'file', line: 0, endLine: Infinity, indent: -1, children: [] };
    const stack: LSPSymbol[] = [root];

    for (const sym of sorted) {
        while (stack.length > 1 && stack[stack.length - 1]!.endLine < sym.line) {
            stack.pop();
        }
        const node: LSPSymbol = { ...sym, children: [] };
        stack[stack.length - 1]!.children!.push(node);
        stack.push(node);
    }

    return root.children!;
}

/**
 * requestLSPSymbols asks the language server for a file's document symbols and
 * answers them nested; flattenSymbols() turns that answer into a flat list.
 *
 * @param filePath Absolute file path
 * @param timeoutMs How long one request may run before the call gives up on it
 * @returns The nested symbols, or null when no client is connected or the
 * request does not answer in time
 */
export async function requestLSPSymbols(
    lspClient: LSPClient | null,
    filePath: string,
    timeoutMs: number = 4000,
): Promise<LSPSymbol[] | null> {
    if (!lspClient) return null;

    const uri = `file://${filePath}`;

    try {
        // The server answers about this buffer, so unsaved edits go to it first.
        lspClient.sync?.();
        const result = await Promise.race([
            lspClient.request('textDocument/documentSymbol', {
                textDocument: { uri },
            }),
            new Promise<never>((_, reject) =>
                setTimeout(() => reject(new Error(t('lsp.symbolTimeout'))), timeoutMs),
            ),
        ]);

        if (!result) return null;

        // The kinds the symbols panel has a row shape for.
        const visibleKinds = new Set(['function', 'method', 'class', 'struct', 'enum', 'interface', 'type', 'typeParameter', 'namespace', 'package', 'module', 'file', 'property', 'field', 'constructor', 'constant', 'event']);
        // The TypeScript language server reports these keyword names for computed properties.
        const skipNames = new Set(['if', 'for', 'while', 'do', 'let', 'const', 'var', 'this', 'super', 'new', 'delete', 'typeof', 'void', 'instanceof', 'in', 'of', 'function', 'class', 'return', 'break', 'continue', 'switch', 'case', 'default', 'try', 'catch', 'finally', 'throw', 'async', 'await', 'yield', 'import', 'export', 'from', 'as', 'is', '<function>', '<class>', '<unknown>']);

        // The language server answers with `DocumentSymbol[]` or `SymbolInformation[]`; an answer of
        // another shape reads as no symbols.
        const symbols = Array.isArray(result) ? result : [];
        const converted = symbols.map(sym => convertSymbol(sym));
        const filtered = converted.filter(s => {
            if (!s.name || skipNames.has(s.name)) return false;
            if (!visibleKinds.has(s.kind)) return false;
            
            // A name of two characters with kind property or constant is a local variable the
            // language server misreports, such as `ch`, `i` or `x`.
            if (s.name.length <= 2 && (s.kind === 'property' || s.kind === 'constant')) {
                return false;
            }
            
            return true;
        });

        // A DocumentSymbol answer is already a tree, so it travels as it is.
        if (converted.some(s => s.children && s.children.length > 0)) {
            return converted;
        }

        return buildTree(filtered);
    } catch {
        return null;
    }
}
