package op

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
)

// Fixed encoding/json/v2 options used by the op layer so all transports emit
// identical deterministic JSON (M-A-10, M-I-04).
var (
	marshalOpts = json.JoinOptions(
		json.Deterministic(true),
		jsontext.EscapeForHTML(false),
	)
	unmarshalStrictOpts = json.JoinOptions(
		json.RejectUnknownMembers(true),
	)
)

// Marshal encodes v once using armari's fixed encoding/json/v2 options.
func Marshal(v any) ([]byte, error) {
	b, err := json.Marshal(v, marshalOpts)
	if err != nil {
		return nil, fmt.Errorf("op marshal: %w", err)
	}
	return b, nil
}

// Unmarshal decodes raw JSON into dst using strict unknown-member rejection.
// Empty input is treated as "{}".
func Unmarshal(raw []byte, dst any) error {
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	if err := json.Unmarshal(raw, dst, unmarshalStrictOpts); err != nil {
		return fmt.Errorf("op unmarshal: %w", err)
	}
	return nil
}

// CanonicalHash returns the SHA-256 hex digest of v serialized with fixed options.
func CanonicalHash(v any) (string, error) {
	b, err := Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}
