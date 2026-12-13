package shell

import (
	"errors"
	"path/filepath"
	"time"

	"github.com/egoist/mygo"

	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/secret"
)

type mygoKeychainClient struct {
	mod mygo.SecretsModule
}

func (c mygoKeychainClient) Get(key string) ([]byte, error) {
	return c.mod.Get(key)
}

func (c mygoKeychainClient) Set(key string, value []byte) error {
	return c.mod.Set(key, value)
}

func (c mygoKeychainClient) Delete(key string) error {
	return c.mod.Delete(key)
}

func classifyMyGoSecretError(err error) error {
	switch {
	case errors.Is(err, mygo.ErrSecretNotFound):
		return secret.ErrNotFound
	case errors.Is(err, errors.ErrUnsupported):
		return secret.ErrUnavailable
	default:
		return nil
	}
}

// openDesktopSecretStore constructs the platform *secret.Store for the desktop
// runtime using mygo.Secrets for OS keychain access without silent fallback
// when the keychain is unavailable (M-C-21). ARMARI_SECRET_STORE=memory is
// handled inside secret.Open for desktop tests.
func openDesktopSecretStore(cfg config.SecretsSettings, readTimeout time.Duration) (*secret.Store, error) {
	var ptOpts secret.PlaintextFileOptions
	if cfg.Backend == string(secret.BackendPlaintextFile) && cfg.FilePath != "" {
		ptOpts = secret.PlaintextFileOptions{
			Dir:      filepath.Dir(cfg.FilePath),
			FileName: filepath.Base(cfg.FilePath),
			OptIn:    true,
		}
	}
	return secret.Open(secret.OpenOptions{
		Mode:    secret.ModeDesktop,
		Backend: secret.BackendKind(cfg.Backend),
		Keychain: secret.KeychainOptions{
			Client:        mygoKeychainClient{mod: mygo.Secrets.Service(resident.SecretServiceName)},
			ReadTimeout:   readTimeout,
			MaxSize:       mygo.MaxSecretSize,
			ClassifyError: classifyMyGoSecretError,
		},
		PlaintextFile: ptOpts,
	})
}
