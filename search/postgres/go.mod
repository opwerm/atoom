module atoom.id/search/postgres

go 1.27.0

toolchain go1.27.5

require (
	atoom.id/search v0.32.0
	atoom.id/search/conformance v0.32.0
	atoom.id/search/engine v0.32.0
	connectrpc.com/connect v1.21.1
	github.com/jackc/pgx/v5 v5.12.0 // below 5.13.0, which drops a file-backed client certificate when TLSConfig is replaced (config.go)
)

require (
	atoom.id/common v0.32.0 // indirect
	atoom.id/search/words v0.32.0 // indirect
	atoom.id/socket v0.32.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.43.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)
