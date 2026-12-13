package model

// Attachment link modes and states (attachments table).
const (
	LinkManaged = "managed"
	LinkLinked  = "linked"

	StateOK      = "ok"
	StateMissing = "missing"
	StateChanged = "changed"
	StateRemote  = "remote"
)

// Attachment is a file belonging to a paper (attachments table). Path is as
// stored: relative to the library directory when managed, absolute when
// linked. Use FileRef for anything shown to users or MCP clients.
type Attachment struct {
	ID           string `json:"id"`
	PaperID      string `json:"paperId"`
	Role         string `json:"role"` // main, supplement, other
	LinkMode     string `json:"linkMode"`
	Path         string `json:"path"`
	ContentType  string `json:"contentType"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
	MTime        int64  `json:"mtime"`
	PageCount    *int   `json:"pageCount,omitempty"`
	HasTextLayer *bool  `json:"hasTextLayer,omitempty"`
	State        string `json:"state"`
	AddedAt      int64  `json:"addedAt"`
}

// FileRef says which file a result points at (spec.md §5.7). Path is
// absolute and computed when returned; SHA256 is the full 64-hex digest.
type FileRef struct {
	AttachmentID string `json:"attachment_id"`
	Path         string `json:"path"`
	SHA256       string `json:"sha256"`
	LinkMode     string `json:"link_mode"`
	State        string `json:"state"`
	Size         int64  `json:"size"`
	PageCount    *int   `json:"page_count"`
}
