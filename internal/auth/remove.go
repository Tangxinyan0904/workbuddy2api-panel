package auth

import (
	"errors"
	"os"

	"github.com/misakano7545/workbuddy2api-panel/internal/safefile"
)

var errCredentialRemoved = errors.New("credential was removed")

// ReadCredentialFile parses a credential and uses its backup if the primary
// file is damaged, just as the account directory loader does.
func ReadCredentialFile(path string) (*Auth, error) {
	var credential *Auth
	_, err := safefile.Read(path, func(raw []byte) bool {
		a, err := Parse(raw)
		if err != nil || a == nil {
			return false
		}
		a.FilePath = path
		credential = a
		return true
	})
	return credential, err
}

// RemoveCredential deletes the persisted credential and prevents this Auth
// handle from writing it back. If the file contains different credentials,
// preserve it for reload. Serializes with SaveAtomic and token updates.
func (a *Auth) RemoveCredential() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	path := a.FilePath
	if path != "" {
		info, err := os.Lstat(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil {
			if !info.Mode().IsRegular() {
				return errors.New("凭证路径不是普通文件")
			}
			onDisk, err := ReadCredentialFile(path)
			if err != nil || onDisk.UID != a.UID || onDisk.EnterpriseID != a.EnterpriseID ||
				onDisk.AccessToken != a.AccessToken || onDisk.RefreshToken != a.RefreshToken {
				return errors.New("磁盘凭证与池内状态不一致，请重载后核对")
			}
		}
		// Do not remove the primary if its backup could not be removed.
		for _, file := range []string{safefile.Bak(path), path} {
			if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	a.removed = true
	return nil
}
