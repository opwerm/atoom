package atoomaws

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"atoom.id/socket"
	"atoom.id/strictjson"
)

// maxFile bounds a configuration file.
const maxFile = 1 << 20

// file is the configuration file of the program (record 0072). The json tags are its member names; a member is read only under that
// exact spelling.
type file struct {
	KeysWithOtherDrivers bool       `json:"keysWithOtherDrivers"`
	Drivers              []instance `json:"drivers"`
}

// instance is one driver that runs: an entry of "drivers".
type instance struct {
	Name        string          `json:"name"`
	Driver      string          `json:"driver"`
	Socket      string          `json:"socket"`
	Listen      *listen         `json:"listen"`
	AllowUids   []uint32        `json:"allowUids"`
	AllowAnyUID bool            `json:"allowAnyUid"`
	SocketGID   uint32          `json:"socketGid"`
	SocketMode  string          `json:"socketMode"`
	Region      string          `json:"region"`
	Endpoint    string          `json:"endpoint"`
	STSEndpoint string          `json:"stsEndpoint"`
	AssumeRole  string          `json:"assumeRole"`
	ExternalID  string          `json:"externalId"`
	Settings    json.RawMessage `json:"settings"`

	unix socket.Config // for a socket
	tls  []string      // for a listener: the flags of socket.TLSFlags
	load loaded        // what the driver's settings give
	key  bool
	aws  awsService
	// The limits of a listener's connections that are not accepted; 0 is the library's default.
	maxUnaccepted int
	acceptTimeout time.Duration
}

// listen is the network listener of an instance: the flags of socket.TLSFlags, and who may call.
type listen struct {
	Address             string   `json:"address"`
	TLSCert             string   `json:"tlsCert"`
	TLSKey              string   `json:"tlsKey"`
	TokenIssuer         string   `json:"tokenIssuer"`
	TokenAudience       string   `json:"tokenAudience"`
	TokenJWKSURL        string   `json:"tokenJwksUrl"`
	TokenJWKSCA         string   `json:"tokenJwksCa"`
	TokenJWKSBearerFile string   `json:"tokenJwksBearerFile"`
	TokenMaxLifetime    string   `json:"tokenMaxLifetime"`
	SPIFFETrustDomain   string   `json:"spiffeTrustDomain"`
	SPIFFECluster       string   `json:"spiffeCluster"`
	SPIFFEBundle        string   `json:"spiffeBundle"`
	Allow               []string `json:"allow"`
	// TLSConfig.MaxUnaccepted and TLSConfig.AcceptTimeout; left out, the library's defaults.
	MaxUnaccepted *int    `json:"maxUnaccepted"`
	AcceptTimeout *string `json:"acceptTimeout"`
}

var (
	instanceName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62})$`)
	// A caller of the network listener is named whole (socket.Workload.String): no pattern.
	callerName = regexp.MustCompile(`^sa:[a-z0-9.-]+/[a-z0-9.-]+$`)
	roleARN    = regexp.MustCompile(`^arn:aws[a-z-]*:iam::[0-9]{12}:role/[A-Za-z0-9+=,.@_/-]+$`)
	// STS's own pattern and limits of an ExternalId.
	externalID = regexp.MustCompile(`^[A-Za-z0-9_+=,.@:/-]+$`) // and 2 to 1224 long, which the engine cannot repeat
)

const (
	// sessionPrefix begins the session name of an assumed role; STS takes 64 characters in all.
	sessionPrefix  = "atoom-aws-"
	sessionNameMax = 64
)

// loadConfig reads and checks a configuration file, every driver's settings included. It makes no AWS client and opens no
// connection. It reads the files that the configuration names for its own judgement: a key driver's declaration, and the CA and
// trust bundle files of a listener. The name and the place of the configuration file do not matter.
func loadConfig(path string) (*file, error) {
	f, err := os.Open(path) //nolint:gosec // the path is the operator's flag
	if err != nil {
		return nil, fmt.Errorf("%s cannot be read", path)
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return nil, fmt.Errorf("%s cannot be read", path)
	}
	if len(raw) > maxFile {
		return nil, fmt.Errorf("%s is over %d bytes", path, maxFile)
	}
	return parseConfig(raw)
}

func parseConfig(raw []byte) (*file, error) {
	obj, ok := strictjson.ParseObject(raw)
	if !ok {
		return nil, errors.New("not one JSON object (or a member is there twice)")
	}
	var c file
	if err := exactMembers("", obj, reflect.TypeFor[file]()); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, typeError("", err)
	}
	if len(c.Drivers) == 0 {
		return nil, errors.New("drivers is empty: nothing to run")
	}
	list, _ := obj.Arr("drivers")
	names, places, audiences := map[string]bool{}, map[string]string{}, map[[2]string]string{}
	var keys, others []string
	for i := range c.Drivers {
		in := &c.Drivers[i]
		if !instanceName.MatchString(in.Name) {
			return nil, fmt.Errorf("drivers[%d]: name is 1 to 63 lower-case letters, digits and '-', not starting with '-'", i)
		}
		if names[in.Name] {
			return nil, fmt.Errorf("%s: two instances have this name", in.Name)
		}
		names[in.Name] = true
		entry, _ := list[i].(*strictjson.Object)
		if err := in.check(entry); err != nil {
			return nil, fmt.Errorf("%s: %w", in.Name, err)
		}
		place := "socket " + filepath.Clean(in.Socket)
		if in.Listen != nil {
			place = "address " + in.Listen.Address
		}
		if other, taken := places[place]; taken {
			return nil, fmt.Errorf("%s: %s is that of %s too: each instance has its own", in.Name, place, other)
		}
		places[place] = in.Name
		if l := in.Listen; l != nil && l.TokenIssuer != "" {
			// A token that one listener takes would be taken by the other: a caller of one could replay it at the other.
			key := [2]string{strings.TrimSuffix(l.TokenIssuer, "/"), l.TokenAudience}
			if other, taken := audiences[key]; taken {
				return nil, fmt.Errorf("%s: tokenIssuer and tokenAudience are those of %s too: give each instance an audience of its own", in.Name, other)
			}
			audiences[key] = in.Name
		}
		if in.key {
			keys = append(keys, in.Name)
		} else {
			others = append(others, in.Name)
		}
	}
	if len(keys) > 0 && len(others) > 0 && !c.KeysWithOtherDrivers {
		return nil, fmt.Errorf("the key instances %s are beside %s in one process: run the keys apart, or say \"keysWithOtherDrivers\": true",
			strings.Join(keys, ", "), strings.Join(others, ", "))
	}
	return &c, nil
}

// check judges one instance; entry is its object as parsed.
func (in *instance) check(entry *strictjson.Object) error {
	d, ok := drivers[in.Driver]
	if !ok {
		return fmt.Errorf("unknown driver %q (%s)", in.Driver, strings.Join(driverIDs(), ", "))
	}
	in.key, in.aws = d.key, d.aws
	switch {
	case (in.Socket == "") == (in.Listen == nil):
		return errors.New("exactly one of socket and listen")
	case in.Listen != nil:
		for _, m := range []string{"allowUids", "allowAnyUid", "socketGid", "socketMode"} {
			if _, set := entry.Get(m); set {
				return fmt.Errorf("%s is for a socket; a listener has listen.allow", m)
			}
		}
		if err := in.checkListen(); err != nil {
			return fmt.Errorf("listen: %w", err)
		}
	default:
		if err := in.checkSocket(entry); err != nil {
			return err
		}
	}
	if _, set := entry.Get("stsEndpoint"); set {
		if err := checkEndpoint("stsEndpoint", in.STSEndpoint); err != nil {
			return err
		}
	}
	if _, set := entry.Get("endpoint"); set {
		if err := checkEndpoint("endpoint", in.Endpoint); err != nil {
			return err
		}
	}
	if in.AssumeRole != "" && !roleARN.MatchString(in.AssumeRole) {
		return errors.New("assumeRole is the ARN of an IAM role")
	}
	if in.AssumeRole != "" && len(sessionPrefix+in.Name) > sessionNameMax {
		return fmt.Errorf("name is at most %d characters with assumeRole: the session is named %s<name>, and STS takes %d",
			sessionNameMax-len(sessionPrefix), sessionPrefix, sessionNameMax)
	}
	if _, set := entry.Get("externalId"); set {
		if in.AssumeRole == "" {
			return errors.New("externalId is for assumeRole")
		}
		if n := len(in.ExternalID); n < 2 || n > 1224 || !externalID.MatchString(in.ExternalID) {
			return errors.New("externalId is 2 to 1224 letters, digits and _+=,.@:/-")
		}
	}
	settings := &strictjson.Object{}
	if v, set := entry.Get("settings"); set {
		if settings, ok = v.(*strictjson.Object); !ok {
			return errors.New("settings is an object")
		}
	}
	load, err := d.load(func(s any) error {
		if err := exactMembers("settings.", settings, reflect.TypeOf(s).Elem()); err != nil {
			return err
		}
		if len(in.Settings) == 0 {
			return nil
		}
		if err := json.Unmarshal(in.Settings, s); err != nil {
			return typeError("settings.", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// A listener's allow list admits a caller to everything the listener serves, and a caller of the first service is not thereby
	// one that may delete.
	if load.deletes && in.Listen != nil {
		return errors.New("settings.allowDelete is for a socket: every caller of listen.allow could delete")
	}
	in.load = load
	return nil
}

// checkSocket makes the socket's configuration through the flags of a thin main (socket.Flags), so that the rules are theirs.
func (in *instance) checkSocket(entry *strictjson.Object) error {
	if !filepath.IsAbs(in.Socket) {
		return errors.New("socket is an absolute path")
	}
	fs := flag.NewFlagSet("socket", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var guard socket.Flags
	guard.Register(fs)
	set := func(name, value string) error {
		if err := fs.Set(name, value); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	}
	if _, listed := entry.Get("allowUids"); listed && len(in.AllowUids) == 0 {
		return errors.New("allowUids is empty: leave it out for the uid of the process")
	}
	for _, uid := range in.AllowUids {
		if err := set("allow-uid", strconv.FormatUint(uint64(uid), 10)); err != nil {
			return err
		}
	}
	if in.AllowAnyUID {
		if err := set("allow-any-uid", "true"); err != nil {
			return err
		}
	}
	if _, given := entry.Get("socketGid"); given {
		if err := set("socket-gid", strconv.FormatUint(uint64(in.SocketGID), 10)); err != nil {
			return err
		}
	}
	if in.SocketMode != "" {
		if err := set("socket-mode", in.SocketMode); err != nil {
			return err
		}
	}
	cfg, err := guard.Config(in.Socket)
	if err != nil {
		return err
	}
	in.unix = cfg
	return nil
}

func (in *instance) checkListen() error {
	l := in.Listen
	_, port, err := net.SplitHostPort(l.Address)
	if err != nil {
		return errors.New("address is host:port or :port")
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return errors.New("address has a port number from 1 to 65535")
	}
	if len(l.Allow) == 0 {
		return errors.New("allow is required: the callers, each sa:<namespace>/<name>")
	}
	for _, a := range l.Allow {
		if !callerName.MatchString(a) {
			return fmt.Errorf("allow: %q is not sa:<namespace>/<name>", a)
		}
	}
	in.maxUnaccepted, in.acceptTimeout = 0, 0
	if l.MaxUnaccepted != nil {
		if *l.MaxUnaccepted <= 0 {
			return errors.New("maxUnaccepted is a positive number")
		}
		in.maxUnaccepted = *l.MaxUnaccepted
	}
	if l.AcceptTimeout != nil {
		d, err := time.ParseDuration(*l.AcceptTimeout)
		if err != nil || d <= 0 {
			return errors.New("acceptTimeout is a positive duration, as 10s")
		}
		in.acceptTimeout = d
	}
	in.tls = nil
	for _, f := range []struct{ flag, value string }{
		{"listen", l.Address}, {"tls-cert", l.TLSCert}, {"tls-key", l.TLSKey},
		{"token-issuer", l.TokenIssuer}, {"token-audience", l.TokenAudience}, {"token-jwks-url", l.TokenJWKSURL},
		{"token-jwks-ca", l.TokenJWKSCA}, {"token-jwks-bearer-file", l.TokenJWKSBearerFile}, {"token-max-lifetime", l.TokenMaxLifetime},
		{"spiffe-trust-domain", l.SPIFFETrustDomain}, {"spiffe-cluster", l.SPIFFECluster}, {"spiffe-bundle", l.SPIFFEBundle},
	} {
		if f.value != "" {
			in.tls = append(in.tls, "--"+f.flag+"="+f.value)
		}
	}
	// The authenticator is made and dropped, so that what serve would refuse is refused here. Its context has ended already: nothing
	// is fetched.
	done, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = in.tlsConfig(done)
	return err
}

// tlsConfig makes the configuration of the listener through the flags of a host (socket.TLSFlags). Allow and Logger are left to the
// caller.
func (in *instance) tlsConfig(ctx context.Context) (socket.TLSConfig, error) {
	fs := flag.NewFlagSet("listen", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var flags socket.TLSFlags
	flags.Register(fs)
	if err := fs.Parse(in.tls); err != nil {
		return socket.TLSConfig{}, err
	}
	cfg, err := flags.Config(ctx)
	cfg.MaxUnaccepted, cfg.AcceptTimeout = in.maxUnaccepted, in.acceptTimeout
	return cfg, err
}

// exactMembers refuses a member of obj that t does not name under exactly that spelling, and a null, at every depth that t describes.
// encoding/json alone would take another spelling of a name.
func exactMembers(at string, obj *strictjson.Object, t reflect.Type) error {
	fields := map[string]reflect.Type{}
	for i := range t.NumField() {
		f := t.Field(i)
		if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); name != "" && name != "-" {
			fields[name] = f.Type
		}
	}
	for i, key := range obj.Keys {
		ft, ok := fields[key]
		if !ok {
			return fmt.Errorf("unknown member %q", at+key)
		}
		if err := exactValue(at+key, obj.Values[i], ft); err != nil {
			return err
		}
	}
	return nil
}

func exactValue(at string, v any, t reflect.Type) error {
	if v == nil {
		return fmt.Errorf("%s is null", at)
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch value := v.(type) {
	case *strictjson.Object:
		switch t.Kind() {
		case reflect.Struct:
			return exactMembers(at+".", value, t)
		case reflect.Map:
			for i, key := range value.Keys {
				if err := exactValue(at+"."+key, value.Values[i], t.Elem()); err != nil {
					return err
				}
			}
		}
	case []any:
		if t.Kind() == reflect.Slice && t != reflect.TypeFor[json.RawMessage]() {
			for i, item := range value {
				if err := exactValue(fmt.Sprintf("%s[%d]", at, i), item, t.Elem()); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// typeError says which member has a value of the wrong type, and never the value.
func typeError(at string, err error) error {
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) && te.Field != "" {
		return fmt.Errorf("%s%s has a value of the wrong type", at, te.Field)
	}
	return fmt.Errorf("%sa value has the wrong type", at)
}
