module atoom.id/largefile/postgres

go 1.27.0

toolchain go1.27.5

require (
	atoom.id/blob/copies v0.39.0
	atoom.id/largefile v0.39.0
	atoom.id/largefile/conformance v0.39.0
	atoom.id/largefile/keep v0.39.0
	atoom.id/socket v0.39.0
	connectrpc.com/connect v1.21.1
	github.com/jackc/pgx/v5 v5.12.0 // below 5.13.0, as in store/postgres
)

require (
	atoom.id/blob v0.39.0 // indirect
	atoom.id/common v0.39.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.43.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)
