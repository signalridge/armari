package testkit

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/fxamacker/cbor/v2"
)

// SoftPasskey is a real ES256 (ECDSA P-256) software WebAuthn
// authenticator for end-to-end cryptographic verification against go-webauthn.
type SoftPasskey struct {
	rpID      string
	origin    string
	credID    []byte
	privKey   *ecdsa.PrivateKey
	signCount uint32
	// NoUserVerification clears the UV flag in assertions (negative tests).
	NoUserVerification bool
}

// WithOrigin returns a copy of the authenticator (same key and credential)
// that reports a different origin in clientDataJSON (negative tests).
func (a *SoftPasskey) WithOrigin(origin string) *SoftPasskey {
	c := *a
	c.origin = origin
	return &c
}

// WithRPID returns a copy of the authenticator (same key and credential) that
// hashes a different RP ID into authenticator data (negative tests).
func (a *SoftPasskey) WithRPID(rpID string) *SoftPasskey {
	c := *a
	c.rpID = rpID
	return &c
}

func NewSoftPasskey(t testing.TB, rpID, origin string) *SoftPasskey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	credID := make([]byte, 16)
	_, _ = rand.Read(credID)
	return &SoftPasskey{
		rpID:    rpID,
		origin:  origin,
		credID:  credID,
		privKey: key,
	}
}

func (a *SoftPasskey) CreateAttestationJSON(t testing.TB, challenge []byte) []byte {
	t.Helper()
	clientData, _ := json.Marshal(map[string]any{
		"type":      "webauthn.create",
		"challenge": base64.RawURLEncoding.EncodeToString(challenge),
		"origin":    a.origin,
	})

	xBytes := a.privKey.PublicKey.X.FillBytes(make([]byte, 32))
	yBytes := a.privKey.PublicKey.Y.FillBytes(make([]byte, 32))
	coseKey, err := cbor.Marshal(map[int]any{
		1:  2,
		3:  -7,
		-1: 1,
		-2: xBytes,
		-3: yBytes,
	})
	if err != nil {
		t.Fatalf("marshal COSE key: %v", err)
	}

	rpHash := sha256.Sum256([]byte(a.rpID))
	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(0x01 | 0x04 | 0x40) // UP | UV | AT
	_ = binary.Write(&authData, binary.BigEndian, a.signCount)
	authData.Write(make([]byte, 16)) // AAGUID
	_ = binary.Write(&authData, binary.BigEndian, uint16(len(a.credID)))
	authData.Write(a.credID)
	authData.Write(coseKey)

	attObj, err := cbor.Marshal(map[string]any{
		"fmt":      "none",
		"attStmt":  map[string]any{},
		"authData": authData.Bytes(),
	})
	if err != nil {
		t.Fatalf("marshal attestationObject: %v", err)
	}

	idB64 := base64.RawURLEncoding.EncodeToString(a.credID)
	payload, _ := json.Marshal(map[string]any{
		"id":    idB64,
		"rawId": idB64,
		"type":  "public-key",
		"response": map[string]any{
			"attestationObject": base64.RawURLEncoding.EncodeToString(attObj),
			"clientDataJSON":    base64.RawURLEncoding.EncodeToString(clientData),
		},
	})
	return payload
}

func (a *SoftPasskey) CreateAssertionJSON(t testing.TB, challenge []byte, nextSignCount uint32) []byte {
	t.Helper()
	a.signCount = nextSignCount
	clientData, _ := json.Marshal(map[string]any{
		"type":      "webauthn.get",
		"challenge": base64.RawURLEncoding.EncodeToString(challenge),
		"origin":    a.origin,
	})
	clientHash := sha256.Sum256(clientData)

	rpHash := sha256.Sum256([]byte(a.rpID))
	var authData bytes.Buffer
	authData.Write(rpHash[:])
	flags := byte(0x01 | 0x04) // UP | UV
	if a.NoUserVerification {
		flags = 0x01
	}
	authData.WriteByte(flags)
	_ = binary.Write(&authData, binary.BigEndian, a.signCount)

	signed := append(append([]byte(nil), authData.Bytes()...), clientHash[:]...)
	digest := sha256.Sum256(signed)
	sig, err := ecdsa.SignASN1(rand.Reader, a.privKey, digest[:])
	if err != nil {
		t.Fatalf("ecdsa.SignASN1: %v", err)
	}

	idB64 := base64.RawURLEncoding.EncodeToString(a.credID)
	payload, _ := json.Marshal(map[string]any{
		"id":    idB64,
		"rawId": idB64,
		"type":  "public-key",
		"response": map[string]any{
			"authenticatorData": base64.RawURLEncoding.EncodeToString(authData.Bytes()),
			"clientDataJSON":    base64.RawURLEncoding.EncodeToString(clientData),
			"signature":         base64.RawURLEncoding.EncodeToString(sig),
			"userHandle":        base64.RawURLEncoding.EncodeToString([]byte("armari-owner-v1")),
		},
	})
	return payload
}
