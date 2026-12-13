package model

// PassageHit is a passage-level result (MCP search_passages).
type PassageHit struct {
	ChunkID    int64    `json:"chunk_id"`
	PaperID    string   `json:"paper_id"`
	Kind       string   `json:"kind,omitempty"`
	Title      string   `json:"title"`
	Section    string   `json:"section,omitempty"`
	Text       string   `json:"text"`
	Highlights [][2]int `json:"highlights,omitempty"`
	File       *FileRef `json:"file"`
	Locator    *Locator `json:"locator,omitempty"`
	Score      float64  `json:"score"`
}
