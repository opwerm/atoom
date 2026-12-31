package postgres

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The host, port, database and user of the settings are part of the connection string BEFORE pgx reads it. pgx chooses by the host
// whether and how to use TLS.

// parse is pgx's configuration of the connection string with the settings' explicit values in it. With a host from the settings no
// attempt without TLS follows one with TLS: prefer is TLS only, while allow keeps both of its attempts.
func (s Settings) parse() (*pgxpool.Config, error) {
	cfg, err := parseDSN(s.DSN)
	if err != nil || (s.Host == "" && s.Port == 0 && s.Database == "" && s.User == "") {
		return cfg, err
	}
	if strings.Contains(s.Host, ",") {
		return nil, errors.New("postgres: the host setting (Host, --host) names one host and holds no comma")
	}
	port := s.Port
	if s.Host != "" && port == 0 {
		port = cfg.ConnConfig.Port // the port of the string's first host
	}
	var set [][2]string
	add := func(key, value string) {
		if value != "" {
			set = append(set, [2]string{key, value})
		}
	}
	add("host", s.Host)
	if port != 0 {
		add("port", strconv.Itoa(int(port)))
	}
	add("dbname", s.Database)
	add("user", s.User)
	cfg, err = parseDSN(withSettings(s.DSN, set))
	if err != nil {
		return nil, err
	}
	// A value that pgx reads otherwise than it was written is refused: it names a server, a database or a role.
	cc := cfg.ConnConfig
	taken := (s.Host == "" || cc.Host == s.Host) && (port == 0 || cc.Port == port) &&
		(s.Database == "" || cc.Database == s.Database) && (s.User == "" || cc.User == s.User)
	for _, fb := range cc.Fallbacks {
		taken = taken && (s.Host == "" || fb.Host == s.Host) && (port == 0 || fb.Port == port)
	}
	if !taken {
		return nil, errors.New("postgres: the connection string does not take the host, port, database or user of the settings")
	}
	if s.Host != "" && cc.TLSConfig != nil { // the first attempt uses TLS, so every one without it would follow
		cc.Fallbacks = slices.DeleteFunc(cc.Fallbacks, func(fb *pgconn.FallbackConfig) bool { return fb.TLSConfig == nil })
	}
	return cfg, nil
}

func parseDSN(dsn string) (*pgxpool.Config, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		// pgx's message may quote the connection string, password included, or a path, and its error type does not tell a string
		// that does not parse from a TLS setting or file that cannot be used.
		var pe *pgconn.ParseConfigError
		if errors.As(err, &pe) {
			return nil, errors.New("postgres: the connection string, or a TLS setting or file that it names, cannot be used")
		}
		return nil, fmt.Errorf("postgres: the connection settings: %w", err)
	}
	return cfg, nil
}

// quoteValue escapes a value for the inside of '...' in a keyword/value connection string.
var quoteValue = strings.NewReplacer(`\`, `\\`, `'`, `\'`)

// withSettings appends the keys and values to a connection string that pgx has parsed, so that they win over the same keys in it.
// Each value arrives as it is and can add no other setting.
func withSettings(dsn string, set [][2]string) string {
	rest, isURL := strings.CutPrefix(dsn, "postgres://")
	if !isURL {
		rest, isURL = strings.CutPrefix(dsn, "postgresql://")
	}
	if isURL {
		// A query parameter wins over the host, port, user and path of the URL. A '?' in the user and password starts no query.
		if i := strings.IndexAny(rest, "@/"); i >= 0 && rest[i] == '@' {
			rest = rest[i+1:]
		}
		sep := "?"
		switch q := strings.IndexByte(rest, '?'); {
		case q < 0:
		case q == len(rest)-1, strings.HasSuffix(rest, "&"): // the query is open: a later '?' is part of a value
			sep = ""
		default:
			sep = "&"
		}
		for _, kv := range set {
			// Every '+' that QueryEscape writes is a space, which a connection URL spells %20.
			dsn += sep + kv[0] + "=" + strings.ReplaceAll(url.QueryEscape(kv[1]), "+", "%20")
			sep = "&"
		}
		return dsn
	}
	// The end of the string must not reach into what follows. A last backslash that escapes nothing means nothing to libpq, and would
	// here escape the space. A last "key=" would take the next setting as its value: it takes '' instead, which parses only then.
	if (len(dsn)-len(strings.TrimRight(dsn, `\`)))%2 == 1 {
		dsn = dsn[:len(dsn)-1]
	}
	if _, err := pgconn.ParseConfig(dsn + " ''"); err == nil {
		dsn += " ''"
	}
	for _, kv := range set {
		dsn += " " + kv[0] + "='" + quoteValue.Replace(kv[1]) + "'"
	}
	return dsn
}
