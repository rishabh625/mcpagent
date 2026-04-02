package main

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

var nonDocIDChars = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

func StableDocumentID(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return "doc_" + sum[:32]
}

func SanitizeDocumentID(id string) string {
	id = strings.TrimSpace(id)
	id = nonDocIDChars.ReplaceAllString(id, "_")
	id = strings.Trim(id, "_")
	if id == "" {
		return ""
	}
	if len(id) > 63 {
		id = id[:63]
	}
	return id
}
