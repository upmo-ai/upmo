export type SourceKind = "markdown" | "file" | "url" | "clip";
export type SourceProvenance = "curated" | "web";
export type SourceStatus = "pending" | "ready" | "indexing" | "failed";

/**
 * A folder of sources. The server sends all five fields. can_edit only hides
 * controls; the server still checks every write.
 */
export interface KnowledgeFolder {
  id: string;
  name: string;
  source_count: number;
  updated_at: string;
  can_edit: boolean;
}

export interface KnowledgeSource {
  id: string;
  title: string;
  kind: SourceKind;
  source_ref: string;
  provenance: SourceProvenance;
  status: SourceStatus;
  revision: number;
  updated_at: string;
  /** Short reason, present only while status is "failed". */
  error?: string;
}

/** One verbatim chunk of a source that matched a search. */
export interface KnowledgeHit {
  source_id: string;
  seq: number;
  body: string;
}

export interface MarkdownInput {
  title: string;
  body: string;
}

export interface UrlInput {
  url: string;
  title?: string;
}

export interface FileInput {
  file: File;
  title?: string;
}

/** A page clip from Pounce: the page address, its title and the page as Markdown. */
export interface ClipInput {
  url: string;
  title: string;
  markdown: string;
}

/** The clip route's answer. skipped is true when the same text was already saved. */
export interface ClipSaved {
  id: string;
  revision: number;
  chunks: number;
  skipped: boolean;
}

export interface KnowledgeApi {
  folders: {
    list(): Promise<KnowledgeFolder[]>;
    create(name: string): Promise<{ id: string }>;
    rename(id: string, name: string): Promise<void>;
    remove(id: string): Promise<void>;
  };
  sources: {
    list(folderId: string): Promise<KnowledgeSource[]>;
    addMarkdown(folderId: string, input: MarkdownInput): Promise<void>;
    addUrl(folderId: string, input: UrlInput): Promise<void>;
    addFile(folderId: string, input: FileInput): Promise<void>;
    addClip(folderId: string, input: ClipInput): Promise<ClipSaved>;
    reingest(folderId: string, sourceId: string): Promise<void>;
    remove(folderId: string, sourceId: string): Promise<void>;
  };
  search(folderId: string, query: string): Promise<KnowledgeHit[]>;
}

export function sourceCount(count: number) {
  return count === 1 ? "1 source" : `${count} sources`;
}

/** The server refuses uploads above this size. */
export const MAX_FILE_BYTES = 32 * 1024 * 1024;

/** Extensions the server converts. Anything else is refused at upload. */
export const FILE_EXTENSIONS = [".pdf", ".docx", ".md", ".txt", ".html", ".htm"] as const;

export function fileExtension(name: string): string {
  const dot = name.lastIndexOf(".");
  return dot < 0 ? "" : name.slice(dot).toLowerCase();
}

export const FOLDER_GONE = "That folder is not in the workspace.";
export const SOURCE_GONE = "That source is not in this folder.";

/** Why a folder name is refused, or null when it is fine. */
export function folderNameProblem(name: string): string | null {
  return name.trim() ? null : "Name the folder.";
}

/** Why a Markdown source is refused, or null when it is fine. */
export function markdownProblem(input: { title: string; body: string }): string | null {
  if (!input.title.trim()) return "Give the source a title.";
  if (!input.body.trim()) return "Paste some Markdown.";
  return null;
}

/** Why a web address is refused, or null when it is fine. */
export function urlProblem(url: string): string | null {
  try {
    const { protocol } = new URL(url.trim());
    if (protocol === "http:" || protocol === "https:") return null;
  } catch {
    // Not an address at all; the sentence below covers it.
  }
  return "Enter a web address that starts with http:// or https://.";
}

/** Why a file cannot be uploaded, or null when it can. */
export function fileProblem(file: { name: string; size: number }): string | null {
  if (!(FILE_EXTENSIONS as readonly string[]).includes(fileExtension(file.name))) {
    return "That file type is not supported. Use PDF, Word, Markdown, text or HTML.";
  }
  if (file.size === 0) return "That file is empty.";
  if (file.size > MAX_FILE_BYTES) return `That file is ${formatBytes(file.size)}. The limit is 32 MiB.`;
  return null;
}

export function formatBytes(bytes: number): string {
  if (bytes >= 1024 * 1024) return `${(bytes / (1024 * 1024)).toFixed(1)} MiB`;
  if (bytes >= 1024) return `${Math.round(bytes / 1024)} KiB`;
  return `${bytes} B`;
}

/** The server stores a short code. This turns it into a sentence. */
export function failureText(error: string | undefined): string {
  switch (error) {
    case "fetch failed":
      return "Upmo could not fetch that address.";
    case "url blocked":
      return "That address is not allowed.";
    case "conversion failed":
      return "Upmo could not read the contents of that source.";
    case "upload refused":
      return "The server refused that file.";
    case "storage failed":
      return "Upmo could not store that file.";
    case "ingest failed":
      return "Upmo could not index that source.";
    case undefined:
    case "":
      return "Upmo could not add that source.";
    default:
      return error;
  }
}
