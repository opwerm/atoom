package service

import (
	"context"
	"time"

	"atoom.id/common/call"
	"atoom.id/driver"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/purpose"
	atoomsocket "atoom.id/socket"
)

// EntryName is the name of the driver's entry in a registry: the driver's id (docs/packages.md).
const EntryName = "key-service"

// EntrySettings are the settings of the entry (record 0037, rule 3); the keys are the json tags, and a key not listed is refused. Each is
// the field of Options of the same name. There is no setting for a token itself, only for its file.
type EntrySettings struct {
	Addresses   []string              `json:"addresses"`
	ServerName  string                `json:"serverName"`
	CAFile      string                `json:"caFile"`
	TokenFile   string                `json:"tokenFile"`
	CertFile    string                `json:"certFile"`
	KeyFile     string                `json:"keyFile"`
	SealPurpose string                `json:"sealPurpose"`
	ScopePrefix string                `json:"scopePrefix"`
	Targets     map[string]Target     `json:"targets"`
	Purposes    []purpose.Declaration `json:"purposes"`
	Proofs      map[string]string     `json:"proofs"`
	MaxCalls    int                   `json:"maxCalls"`
	MaxBatch    int                   `json:"maxBatch"`
	TryTimeout  string                `json:"tryTimeout"`
}

// Entry is the driver as a registry binds it (package driver, record 0037), in process. It checks the roots (Service.Check), so a host
// does not start when the service cannot be reached or a right is missing. A host that binds it sees key material in the clear in its
// own process, and hardens its own main first (atoom.id/common/harden, records 0049 and 0055); the entry does not.
func Entry() driver.Entry[keyv1alpha1connect.KeyStoreServiceClient] {
	return driver.Entry[keyv1alpha1connect.KeyStoreServiceClient]{
		Name: EntryName,
		Port: "key",
		Open: func(ctx context.Context, settings driver.Settings) (keyv1alpha1connect.KeyStoreServiceClient, func(), error) {
			s, err := driver.Decode[EntrySettings](settings)
			if err != nil {
				return nil, nil, err
			}
			if len(s.Addresses) == 0 || len(s.Purposes) == 0 {
				return nil, nil, driver.SettingsError("addresses and purposes are required")
			}
			var try time.Duration
			if s.TryTimeout != "" {
				if try, err = time.ParseDuration(s.TryTimeout); err != nil {
					return nil, nil, driver.SettingsError("tryTimeout is not a duration such as 5s")
				}
			}
			svc, err := New(Options{
				Addresses: s.Addresses, ServerName: s.ServerName, CAFile: s.CAFile, TokenFile: s.TokenFile, CertFile: s.CertFile,
				KeyFile: s.KeyFile, SealPurpose: s.SealPurpose, ScopePrefix: s.ScopePrefix, Targets: s.Targets, Purposes: s.Purposes,
				Proofs: s.Proofs, MaxCalls: s.MaxCalls, MaxBatch: s.MaxBatch, TryTimeout: try,
			})
			if err != nil {
				return nil, nil, driver.SettingsError("%v", err)
			}
			if err := svc.Check(ctx); err != nil {
				svc.Close()
				return nil, nil, err
			}
			path, h := svc.Handler()
			hc, stop := atoomsocket.InProcess(path, h)
			return keyv1alpha1connect.NewKeyStoreServiceClient(hc, "http://key", call.ClientOptions()...), func() { stop(); svc.Close() }, nil
		},
	}
}
