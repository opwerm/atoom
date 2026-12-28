package openbao

import (
	"context"

	"atoom.id/common/call"
	"atoom.id/driver"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/purpose"
	atoomsocket "atoom.id/socket"
)

// EntryName is the name of the driver's entry in a registry: the driver's id (docs/packages.md).
const EntryName = "key-openbao"

// EntrySettings are the settings of the entry (record 0037, rule 3); the keys are the json tags, and a key not listed is refused. Each is
// the field of Options of the same name. There is no setting for a token itself, only for its file.
type EntrySettings struct {
	Address   string                `json:"address"`
	CAFile    string                `json:"caFile"`
	Mount     string                `json:"mount"`
	KeyPrefix string                `json:"keyPrefix"`
	KeyNames  map[string]string     `json:"keyNames"`
	Purposes  []purpose.Declaration `json:"purposes"`
	TokenFile string                `json:"tokenFile"`
	JWTFile   string                `json:"jwtFile"`
	Role      string                `json:"role"`
	AuthMount string                `json:"authMount"`
}

// Entry is the driver as a registry binds it (package driver, record 0037), in process. It checks the keys (Service.Check), so a host
// does not start when a key is absent or unfit or OpenBao cannot be reached. A host that binds it with a ROOT purpose that allows decrypt
// or encrypt sees key material in the clear in its own process, and hardens its own main first (atoom.id/common/harden, records 0049 and
// 0055); the entry does not.
func Entry() driver.Entry[keyv1alpha1connect.KeyStoreServiceClient] {
	return driver.Entry[keyv1alpha1connect.KeyStoreServiceClient]{
		Name: EntryName,
		Port: "key",
		Open: func(ctx context.Context, settings driver.Settings) (keyv1alpha1connect.KeyStoreServiceClient, func(), error) {
			s, err := driver.Decode[EntrySettings](settings)
			if err != nil {
				return nil, nil, err
			}
			if s.Address == "" || len(s.Purposes) == 0 {
				return nil, nil, driver.SettingsError("address and purposes are required")
			}
			svc, err := New(Options{
				Address: s.Address, CAFile: s.CAFile, Mount: s.Mount, KeyPrefix: s.KeyPrefix, KeyNames: s.KeyNames, Purposes: s.Purposes,
				TokenFile: s.TokenFile, JWTFile: s.JWTFile, Role: s.Role, AuthMount: s.AuthMount,
			})
			if err != nil {
				return nil, nil, driver.SettingsError("%v", err)
			}
			if err := svc.Check(ctx); err != nil {
				return nil, nil, err
			}
			path, h := svc.Handler()
			hc, stop := atoomsocket.InProcess(path, h)
			return keyv1alpha1connect.NewKeyStoreServiceClient(hc, "http://key", call.ClientOptions()...), stop, nil
		},
	}
}
