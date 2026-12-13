package sched

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
)

var riverTagPattern = regexp.MustCompile(`^\w[\w\-]+\w$`)

// PaperTags returns River tags associating a job with paperID when valid.
func PaperTags(paperID string) []string {
	if paperID == "" {
		return nil
	}
	tag := "paper-" + paperID
	if !riverTagPattern.MatchString(tag) || len(tag) > 255 {
		return nil
	}
	return []string{tag}
}

// DedupeKey builds a deterministic length-prefixed deduplication key for a job.
func DedupeKey(kind string, parts ...string) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%d:%s|", len(kind), kind)
	for _, part := range parts {
		_, _ = fmt.Fprintf(h, "%d:%s|", len(part), part)
	}
	return kind + ":" + hex.EncodeToString(h.Sum(nil))
}
