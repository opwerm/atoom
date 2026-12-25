package atoomaws

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/common/harden"
	"atoom.id/socket"
)

// The members of a socket are the guard's: a uid that is not listed is refused with the reason caller, and the mode is applied.
func TestTheGuardOfAnInstance(t *testing.T) {
	_, endpoint := store(t, "v")
	dir := shortDir(t)
	mine, others := filepath.Join(dir, "mine"), filepath.Join(dir, "others")
	path := write(t, "c", fmt.Sprintf(`{"drivers":[
		{"name":"a","driver":"source-ssm","socket":%q,"endpoint":%q,"allowUids":[%d],"socketMode":"0660"},
		{"name":"b","driver":"source-ssm","socket":%q,"endpoint":%q,"allowUids":[%d]}]}`,
		mine, endpoint, os.Geteuid(), others, endpoint, os.Geteuid()+1))
	running(t, path)
	if fi, err := os.Stat(mine); err != nil || fi.Mode().Perm() != 0o660 {
		t.Fatalf("the mode: %v %v", fi, err)
	}
	if _, err := read(t, socket.Client(mine), "http://source"); err != nil {
		t.Fatal(err)
	}
	if _, err := read(t, socket.Client(others), "http://source"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("a uid that is not listed: %v", err)
	}
}

// The program hardens (records 0049 and 0055), so nothing it links may serve a debug endpoint.
func TestTheProgramLinksNoDebugEndpoint(t *testing.T) {
	if err := harden.CheckNoDebug(http.DefaultServeMux); err != nil {
		t.Fatal(err)
	}
}
