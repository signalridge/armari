package model

// Annotation is a highlight, underline, note or image area on a page.
type Annotation struct {
	ID           string `json:"id"`
	AttachmentID string `json:"attachmentId"`
	Type         string `json:"type"` // highlight, underline, note, image
	Text         string `json:"text,omitempty"`
	Comment      string `json:"comment,omitempty"`
	Color        string `json:"color,omitempty"`
	PageIndex    int    `json:"pageIndex"`
	PageLabel    string `json:"pageLabel,omitempty"`
	Rects        []Rect `json:"rects"`
	SortIndex    string `json:"sortIndex"`
	CreatedAt    int64  `json:"createdAt"`
	UpdatedAt    int64  `json:"updatedAt"`
}

// CreateAnnotationInput creates a new PDF annotation.
type CreateAnnotationInput struct {
	AttachmentID string `json:"attachmentId"`
	Type         string `json:"type"` // highlight | underline | note | image
	Text         string `json:"text,omitempty"`
	Comment      string `json:"comment,omitempty"`
	Color        string `json:"color,omitempty"`
	PageIndex    int    `json:"pageIndex"`
	PageLabel    string `json:"pageLabel,omitempty"`
	Rects        []Rect `json:"rects"`
	SortIndex    string `json:"sortIndex,omitempty"`
}

// AnnotationExportOptions configures Markdown export of PDF annotations.
type AnnotationExportOptions struct {
	Title       string `json:"title,omitempty"`
	CitationKey string `json:"citationKey,omitempty"`
	Template    string `json:"template,omitempty"`
}
