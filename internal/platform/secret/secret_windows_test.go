//go:build windows

package secret

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestPlaintextFileBackendWindowsOwnerOnlyDACL(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "secrets-win")

	b, err := NewPlaintextFileBackend(PlaintextFileOptions{Dir: dir, OptIn: true})
	if err != nil {
		t.Fatalf("NewPlaintextFileBackend: %v", err)
	}
	s := NewStore(b)
	if err := s.Set(ctx, SlotLLMAPIKey, "sk-win-secret"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got, err := s.Get(ctx, SlotLLMAPIKey); err != nil || got != "sk-win-secret" {
		t.Fatalf("Get = (%q, %v), want sk-win-secret", got, err)
	}

	// Verify the written file has owner == currentUserSID and a protected owner-only DACL.
	secFile := filepath.Join(dir, defaultPlaintextFileName)
	sd, err := windows.GetNamedSecurityInfo(
		secFile,
		windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION,
	)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo: %v", err)
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		t.Fatalf("sd.Owner: %v", err)
	}
	userSID, err := currentUserSID()
	if err != nil {
		t.Fatalf("currentUserSID: %v", err)
	}
	if !userSID.Equals(owner) {
		t.Fatalf("secret file owner = %s, want currentUserSID %s", owner.String(), userSID.String())
	}
	if ctrl, _, err := sd.Control(); err != nil || ctrl&windows.SE_DACL_PROTECTED == 0 {
		t.Fatalf("secret file DACL control = %#x (err=%v), want SE_DACL_PROTECTED", ctrl, err)
	}

	// Granting Everyone read access on the secrets file must fail closed.
	worldSID, err := windows.CreateWellKnownSid(windows.WinWorldSid)
	if err != nil {
		t.Fatalf("CreateWellKnownSid: %v", err)
	}
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{
		{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.GRANT_ACCESS,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_USER,
				TrusteeValue: windows.TrusteeValueFromSID(userSID),
			},
		},
		{
			AccessPermissions: windows.GENERIC_READ,
			AccessMode:        windows.GRANT_ACCESS,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
				TrusteeValue: windows.TrusteeValueFromSID(worldSID),
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("ACLFromEntries: %v", err)
	}
	if err := windows.SetNamedSecurityInfo(
		secFile,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, acl, nil,
	); err != nil {
		t.Fatalf("SetNamedSecurityInfo: %v", err)
	}
	if _, err := s.Get(ctx, SlotLLMAPIKey); !errors.Is(err, ErrInsecurePermissions) {
		t.Fatalf("Get with Everyone ACE err = %v, want ErrInsecurePermissions", err)
	}
}
