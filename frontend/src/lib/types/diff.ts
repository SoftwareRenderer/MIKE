/** InlineDiffSegment is one word-level span inside a changed row. */
export interface InlineDiffSegment {
    key: string;
    text: string;
    tone: 'added' | 'removed' | 'context';
}

/**
 * DiffBlock is one contiguous run of changed rows inside a hunk, in the coordinates the hunk's own @@
 * header uses: a run with nothing on one side counts 0 there and names the line it sits against. The panel
 * names a block revert with these numbers, and the server matches them against the patch it reads itself.
 */
export interface DiffBlock {
    oldStart: number;
    oldLines: number;
    newStart: number;
    newLines: number;
}

/** DiffRow is one row of a parsed diff. */
export interface DiffRow {
    /** The key the caller renders the row by; absent means the caller keys it by position. */
    key?: string;
    /** Which file the row's gutter number counts from: a removed row numbers from the old file and
     *  every other row from the new one. null on a header row. */
    lineNumber: number | null;
    variant: 'context' | 'added' | 'removed';
    /** The row's text without its leading +/- marker. Absent when `segments` carries the row. */
    text?: string;
    /** Word-level spans, set on a paired removed and added row. */
    segments?: InlineDiffSegment[];
    /** The run this row opens, and nothing else. The revert control is drawn on the row that carries it. */
    block?: DiffBlock;
}

/** ApiDiffRow is a diff row as the API answers it: variant and tone are strings, not strict literals. */
export interface ApiDiffRow {
    key?: string;
    lineNumber: number | null;
    variant: string;
    text?: string;
    segments?: Array<{ key: string; text: string; tone: string }>;
    block?: DiffBlock;
}

/** DiffImageSection says which half of the diff panel a file came from: the working sections compare HEAD
 *  against the files on disk, and the committed section compares two commits. */
export type DiffImageSection = 'working' | 'committed';

/** DiffImageRefs names the commits one section reads a file from. `new` omitted means the file as it stands on disk. */
interface DiffImageRefs {
    old?: string;
    new?: string;
}

/** DiffImageSource names the project that owns a binary file, and what each section of the panel compares. */
export interface DiffImageSource {
    project: string;
    task?: string;
    working?: DiffImageRefs;
    committed?: DiffImageRefs;
}

/** DiffImageRequest is one "View image" click, in the shape ImageDiffModal and GET /api/fs/read?kind=image
 *  take. */
export interface DiffImageRequest {
    path: string;
    displayPath: string;
    oldPath: string;
    oldRef: string;
    newRef: string;
}

/**
 * DiffBinaryPreviewRequest is one "Preview" click on a binary file an installed extension renders, in the
 * shape BinaryPreviewModal and GET /api/fs/read?kind=bytes take. `baseRef` is empty when the change only
 * created the file.
 */
export interface DiffBinaryPreviewRequest {
    path: string;
    displayPath: string;
    baseRef: string;
}

/** DiffArchiveRequest is one "List contents" click, in the shape ArchiveModal and GET /api/fs/archive take. */
export interface DiffArchiveRequest {
    path: string;
    /** What the row is called where it was clicked, rename included. */
    displayPath: string;
    /** The side of the comparison to read; empty is the file on disk. */
    ref: string;
}

/**
 * DiffManifest is the manifest body `/tasks/{id}/diff` answers with, and the body the `diff_changed`
 * frame carries — one shape over two transports (`api.diffManifest` and `Server.broadcastTaskDiff` in
 * Go). Every field is optional because the route answers differently per query: the per-file manifest
 * here, or the patch text in `TaskDiff`'s own fields, and a cached body may hold only one of the two.
 */
export interface DiffManifest {
    /** Per-file metadata keyed by path. Never the patch text: rows come from `/diff/file`. */
    files?: Record<string, DiffManifestEntry>;
    short_stat?: string;
    /** The ref the diff was taken against, so a later comparison can name it. */
    base_ref?: string;
}

/**
 * DiffManifestEntry is one entry of that manifest — `api.diffManifestFile` in Go. The names are its JSON
 * tags, and the pair of them is the whole contract: the manifest says which files changed and how big the
 * change is, never the patch text, which arrives per file from `/diff/file`.
 */
interface DiffManifestEntry {
    hash: string;
    /** `tracked` or `untracked` — which half of the worktree the entry describes. */
    type: string;
    added?: number;
    removed?: number;
    truncated?: boolean;
    origAdded?: number;
    origRemoved?: number;
    /** Total line count, set for an untracked file whose lines were omitted. */
    line_count?: number;
    file_size?: number;
    is_binary?: boolean;
    /** A file the change created or removed. */
    isNew?: boolean;
    isDeleted?: boolean;
    /** The side a rename moved from. */
    origPath?: string;
    /** The path is staged in the index. */
    staged?: boolean;
    hasWorking?: boolean;
    hasCommitted?: boolean;
}

/**
 * DiffFileResponse is one file read back from `/diff/file`: the rows the panel renders plus the stats that
 * decide how to label them. `committedRows` is the committed half of the same file, present when the panel
 * shows working and committed changes side by side.
 *
 * The names follow `git.TrackedDiffFile`, which spells them `fileSize` and `isBinary` — unlike the
 * manifest entry above, which is a different Go struct and spells them `file_size` and `is_binary`. Both
 * are pinned to their struct: renaming either one silently drops the value.
 */
export interface DiffFileResponse {
    type?: string;
    lines?: string[];
    line_count?: number;
    rows?: ApiDiffRow[];
    committedRows?: ApiDiffRow[];
    truncated?: boolean;
    origAdded?: number;
    origRemoved?: number;
    isBinary?: boolean;
    fileSize?: number;
    isNew?: boolean;
    isDeleted?: boolean;
    /** The side a rename moved from. */
    origPath?: string;
    hasWorking?: boolean;
    hasCommitted?: boolean;
}

/** DiffFile is one file group of a unified diff, parsed once by `$lib/utils/diff-parser.ts`. */
export interface DiffFile {
    /** The file path the diff names. */
    path: string;
    /** The path before a rename. */
    origPath?: string;
    /** The file's rows. Empty for a binary or oversized file. */
    rows: DiffRow[];
    /** The rows committed to the branch since baseRef. */
    committedRows?: DiffRow[];
    added: number;
    removed: number;
    /** Bytes, set when the file is binary or too large to diff. */
    fileSize?: number;
    isBinary?: boolean;
    /** Git reported more changes than these rows hold. */
    truncated?: boolean;
    /** The added count before truncation, which the header shows. */
    origAdded?: number;
    /** The removed count before truncation, which the header shows. */
    origRemoved?: number;
    /** The path is staged in the git index. */
    staged?: boolean;
    /** The comparison removed the file: its patch side is /dev/null. */
    isDeleted?: boolean;
    /** The comparison created the file: its patch side is /dev/null. */
    isNewFile?: boolean;
    /** The working tree changes this file. */
    hasWorking?: boolean;
    /** The branch changed this file since the base. */
    hasCommitted?: boolean;
    /** What `rows` holds for this entry. Absent means the rows arrived with it, so an empty `rows` is the
     *  truth — the case for every producer except the working-tree manifest. `pending` and `loading` say
     *  the opposite: the file is listed and unread, so an empty `rows` is not an empty file. `failed`
     *  stops the asking, and the panel answers it with the control that asks again. */
    rowsState?: 'pending' | 'loading' | 'loaded' | 'failed';
}
