//go:build windows

package secret

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ensurePrivateDir creates dir if needed and enforces an owner-only protected
// NTFS DACL restricted to the current user SID (spec §20.5).
func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("secret: create private dir %q: %w", dir, err)
	}
	reparse, err := isReparsePoint(dir)
	if err != nil {
		return fmt.Errorf("secret: inspect private dir %q: %w", dir, err)
	}
	if reparse {
		return fmt.Errorf("%w: %q is a symlink or reparse point", ErrInsecurePermissions, dir)
	}

	userSID, err := currentUserSID()
	if err != nil {
		return fmt.Errorf("secret: resolve current user SID: %w", err)
	}
	if err := applyOwnerOnlySecurity(dir, userSID, true); err != nil {
		return fmt.Errorf("secret: apply owner-only ACL to %q: %w", dir, err)
	}
	return verifyPrivateDir(dir)
}

// ensurePrivateFileSecurity stamps the current user SID as owner and sets a
// protected owner-only DACL on a regular file before it is renamed into place.
func ensurePrivateFileSecurity(path string) error {
	userSID, err := currentUserSID()
	if err != nil {
		return fmt.Errorf("secret: resolve current user SID: %w", err)
	}
	if err := applyOwnerOnlySecurity(path, userSID, false); err != nil {
		return fmt.Errorf("secret: apply owner-only ACL to %q: %w", path, err)
	}
	return nil
}

func applyOwnerOnlySecurity(path string, userSID *windows.SID, inherit bool) error {
	inheritance := uint32(windows.NO_INHERITANCE)
	if inherit {
		inheritance = windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT
	}
	entries := []windows.EXPLICIT_ACCESS{
		{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       inheritance,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_USER,
				TrusteeValue: windows.TrusteeValueFromSID(userSID),
			},
		},
	}
	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		userSID,
		nil,
		acl,
		nil,
	)
}

func verifyPrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("secret: stat private dir %q: %w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w: %q is not a private directory", ErrInsecurePermissions, dir)
	}
	if reparse, rerr := isReparsePoint(dir); rerr != nil {
		return fmt.Errorf("secret: inspect private dir %q: %w", dir, rerr)
	} else if reparse {
		return fmt.Errorf("%w: %q is a reparse point", ErrInsecurePermissions, dir)
	}
	return verifyOwnerOnlySecurity(dir, true)
}

func verifyPrivateFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %q is not a regular file", ErrInsecurePermissions, path)
	}
	if reparse, rerr := isReparsePoint(path); rerr != nil {
		return fmt.Errorf("secret: inspect private file %q: %w", path, rerr)
	} else if reparse {
		return fmt.Errorf("%w: %q is a reparse point", ErrInsecurePermissions, path)
	}
	return verifyOwnerOnlySecurity(path, false)
}

func verifyOwnerOnlySecurity(path string, requireProtected bool) error {
	userSID, err := currentUserSID()
	if err != nil {
		return fmt.Errorf("secret: resolve current user SID: %w", err)
	}
	sd, err := windows.GetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION,
	)
	if err != nil {
		return fmt.Errorf("secret: query NTFS security for %q: %w", path, err)
	}
	if sd == nil {
		return fmt.Errorf("%w: %q has no security descriptor", ErrInsecurePermissions, path)
	}

	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return fmt.Errorf("%w: %q has unreadable owner", ErrInsecurePermissions, path)
	}
	if !userSID.Equals(owner) && !isAllowedElevatedTokenOwner(owner) {
		return fmt.Errorf("%w: %q is not owned by current user", ErrInsecurePermissions, path)
	}

	if requireProtected {
		ctrl, _, err := sd.Control()
		if err != nil {
			return fmt.Errorf("%w: %q unreadable security control flags: %v", ErrInsecurePermissions, path, err)
		}
		if ctrl&windows.SE_DACL_PROTECTED == 0 {
			return fmt.Errorf("%w: directory %q DACL is not protected against inherited access", ErrInsecurePermissions, path)
		}
	}

	dacl, defaulted, err := sd.DACL()
	if err != nil || dacl == nil || defaulted {
		return fmt.Errorf("%w: %q lacks an explicit NTFS DACL", ErrInsecurePermissions, path)
	}

	ownerAllowed := false
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil || ace == nil {
			return fmt.Errorf("%w: %q unreadable ACE at index %d", ErrInsecurePermissions, path, i)
		}
		switch ace.Header.AceType {
		case windows.ACCESS_ALLOWED_ACE_TYPE:
			entrySID := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
			if !userSID.Equals(entrySID) {
				return fmt.Errorf("%w: %q grants access to non-owner SID %s", ErrInsecurePermissions, path, entrySID.String())
			}
			ownerAllowed = true
		case windows.ACCESS_DENIED_ACE_TYPE:
			continue
		default:
			return fmt.Errorf("%w: %q contains unsupported ACE type %d", ErrInsecurePermissions, path, ace.Header.AceType)
		}
	}
	if !ownerAllowed {
		return fmt.Errorf("%w: %q grants no owner access", ErrInsecurePermissions, path)
	}
	return nil
}

func currentUserSID() (*windows.SID, error) {
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	if tu == nil || tu.User.Sid == nil {
		return nil, fmt.Errorf("token user SID is empty")
	}
	return tu.User.Sid, nil
}

type tokenOwnerInfo struct {
	Owner *windows.SID
}

func currentProcessTokenOwnerSID() (*windows.SID, error) {
	tok := windows.GetCurrentProcessToken()
	var needed uint32
	err := windows.GetTokenInformation(tok, windows.TokenOwner, nil, 0, &needed)
	if err != nil && !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
		return nil, err
	}
	if needed == 0 {
		return nil, fmt.Errorf("token owner size is empty")
	}
	buf := make([]byte, needed)
	if err := windows.GetTokenInformation(tok, windows.TokenOwner, &buf[0], needed, &needed); err != nil {
		return nil, err
	}
	to := (*tokenOwnerInfo)(unsafe.Pointer(&buf[0]))
	if to.Owner == nil {
		return nil, fmt.Errorf("token owner SID is empty")
	}
	return to.Owner, nil
}

// isAllowedElevatedTokenOwner accepts BUILTIN\Administrators as file/dir owner
// only when the current process token is UAC-elevated and its TokenOwner is
// BUILTIN\Administrators (which Windows assigns by default to new objects).
func isAllowedElevatedTokenOwner(owner *windows.SID) bool {
	if owner == nil {
		return false
	}
	tok := windows.GetCurrentProcessToken()
	if !tok.IsElevated() {
		return false
	}
	adminsSID, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil || !adminsSID.Equals(owner) {
		return false
	}
	tokOwner, err := currentProcessTokenOwnerSID()
	if err != nil {
		return false
	}
	return tokOwner.Equals(owner)
}

func isReparsePoint(path string) (bool, error) {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	attrs, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return false, err
	}
	return attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0, nil
}
