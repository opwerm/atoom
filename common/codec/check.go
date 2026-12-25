package codec

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"connectrpc.com/connect"
)

// canary is the value of the malformed request of CheckNoEcho: made up, and found in no honest answer.
const canary = "atoom-made-up-secret!"

// CheckNoEcho sends one malformed JSON request to a unary procedure and fails when the answer holds the value that was sent, or when
// the request is not refused as invalid_argument. It is the case of the conformance kits: the request is a JSON string where the
// message belongs, which no procedure reads, so it works for every contract and for a server in any language. procedure is the
// generated constant, "/package.Service/Method".
func CheckNoEcho(ctx context.Context, client connect.HTTPClient, baseURL, procedure string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+procedure, strings.NewReader(`"`+canary+`"`))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("a malformed JSON request: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("a malformed JSON request: read the answer: %w", err)
	}
	// The answer is not quoted here when it holds the value: the kit must not repeat what it forbids.
	if strings.Contains(string(answer), "made-up") {
		return fmt.Errorf("the answer to a malformed JSON request holds a value of the request (status %d)", res.StatusCode)
	}
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(string(answer), `"invalid_argument"`) {
		return fmt.Errorf("a malformed JSON request: status %d, want 400 and invalid_argument: %s", res.StatusCode, answer)
	}
	return nil
}
