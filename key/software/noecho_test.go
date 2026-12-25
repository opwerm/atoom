package software_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"atoom.id/key/purpose"
	"atoom.id/key/software"
)

// A request the driver cannot read is refused by connect-go before the handler, and the answer must hold no value of it: the plaintext
// of Encrypt is key material.
func TestAMalformedRequestIsNotEchoed(t *testing.T) {
	svc, err := software.New(software.Options{StateDir: filepath.Join(shortDir(t), "state"), Purposes: purpose.Reference()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle(svc.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	const secret = "made-up-secret!"
	for name, body := range map[string]string{
		"a bytes field that is not base64": `{"purpose":"p","plaintext":"` + secret + `"}`,
		"a string where an object belongs": `{"context":"` + secret + `"}`,
		"a number where a string belongs":  `{"purpose":918273645}`,
		"a string that is the message":     `"` + secret + `"`,
		"a value with no quotes":           `{"plaintext":` + secret + `}`,
		"a member given twice":             `{"` + secret + `":1,"purpose":"a","purpose":"` + secret + `"}`,
	} {
		for _, contentType := range []string{"application/json", "application/json; charset=utf-8"} {
			res, err := srv.Client().Post(srv.URL+"/atoom.key.v1alpha1.KeyStoreService/Encrypt", contentType, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			answer, err := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if res.StatusCode != http.StatusBadRequest {
				t.Errorf("%s (%s): status %d, want 400: %s", name, contentType, res.StatusCode, answer)
			}
			for _, v := range []string{"made-up", "918273645"} {
				if strings.Contains(string(answer), v) {
					t.Errorf("%s (%s): the answer holds a value of the request: %s", name, contentType, answer)
				}
			}
		}
	}
}
