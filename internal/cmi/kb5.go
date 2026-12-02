package cmi

import "time"

// KB5 (ADR-0001 D81, contract 1.8.0): reports on a source, the import of an archive, the outline of a document and the answer to an
// upload that turned out to be a duplicate.

// Limits of the texts of a report (characters, as the writer counts them).
const (
	MaxReportText  = 2000
	MaxReportWhere = 1000
	MaxReportNote  = 2000
)

// Report states.
const (
	ReportOpen     = "open"
	ReportResolved = "resolved"
)

// Report is a member's report that a source is wrong, out of date or unclear. It lives only in CMI. The words are the
// reporter's personal data: a subject erasure replaces text and reportedBy with a placeholder.
type Report struct {
	ID         string    `json:"reportId"`
	DocumentID string    `json:"documentId"`
	URI        string    `json:"uri"`
	Title      string    `json:"title"`
	Where      string    `json:"where,omitempty"`
	Text       string    `json:"text"`
	ReportedBy string    `json:"reportedBy"`
	ReportedAt time.Time `json:"reportedAt"`
	Status     string    `json:"status"`
	ResolvedBy string    `json:"resolvedBy,omitempty"`
	ResolvedAt time.Time `json:"resolvedAt,omitzero"`
	Note       string    `json:"note,omitempty"`
}

// Import states.
const (
	ImportRunning = "running"
	ImportDone    = "done"
	ImportFailed  = "failed"
)

// ImportEntry is what became of one file of an archive: the document it became, the document it duplicated, or why it was not taken.
type ImportEntry struct {
	Path        string       `json:"path"`
	URI         string       `json:"uri"`
	DocumentID  string       `json:"documentId,omitempty"`
	DuplicateOf *DuplicateOf `json:"duplicateOf,omitempty"`
	Error       string       `json:"error,omitempty"`
}

// ImportCounts counts the entries finished so far.
type ImportCounts struct {
	Total      int `json:"total"`
	Imported   int `json:"imported"`
	Duplicates int `json:"duplicates"`
	Errors     int `json:"errors"`
}

// Import is the background job that expands an archive into documents.
type Import struct {
	ID      string        `json:"importId"`
	Status  string        `json:"status"`
	Entries []ImportEntry `json:"entries"`
	Counts  ImportCounts  `json:"counts"`
	Error   string        `json:"error,omitempty"` // why the whole package was refused or the job failed
	Next    string        `json:"next,omitempty"`  // the cursor of the next page of entries (?after=)
}

// DuplicateOf names the document that holds the content an upload repeated.
type DuplicateOf struct {
	DocumentID string `json:"documentId,omitempty"`
	URI        string `json:"uri,omitempty"`
	Reason     string `json:"reason,omitempty"` // on a duplicate version whose document is gone (status orphaned): withdrawn, expired, erased, failed or replaced - upload again
}

// OriginalDuplicate is the answer to the storing of an original that another document of the base already holds.
type OriginalDuplicate struct {
	DuplicateOf DuplicateOf `json:"duplicateOf"`
}

// OutlineEntry is one place of a document: where it is, a line to show for it, and how many chunks it has. No text.
type OutlineEntry struct {
	Locator    Locator `json:"locator"`
	Label      string  `json:"label"`
	ChunkCount int     `json:"chunkCount"`
}

// Outline is the places of the current version of a document.
type Outline struct {
	DocumentID string         `json:"documentId"`
	Version    int            `json:"version"`
	Outline    []OutlineEntry `json:"outline"`
}

// MemberKnowledgeBase is a base as a member's page lists it (1.8.0, D81): what it is and what the caller may do with it. The flags are
// decided in the database by the rules of the writes: the owner writes a personal base; the managers (by subject or by a role the caller
// holds) write a unit base; an administrator writes an enterprise base and manages every base but a personal one.
type MemberKnowledgeBase struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Scope       struct {
		Kind string `json:"kind"`
	} `json:"scope"`
	Source    string `json:"source"`
	Status    string `json:"status"`
	CanWrite  bool   `json:"canWrite"`
	CanManage bool   `json:"canManage"`
}
