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

// madeUpName is the name of the request of CheckUnknownName, which no contract declares.
const madeUpName = "atoom_made_up_name"

// CheckUnknownName sends one JSON request with a name that no contract declares to a unary procedure and fails unless the answer is
// the refusal of record 0104: invalid_argument, reason "unknown_name", without the value that was sent. It is a case for the
// conformance kits, for a contract that refuses such a request. procedure is the generated constant, "/package.Service/Method".
func CheckUnknownName(ctx context.Context, client connect.HTTPClient, baseURL, procedure string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+procedure, strings.NewReader(`{"`+madeUpName+`":"`+canary+`"}`))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("a request with an unknown name: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("a request with an unknown name: read the answer: %w", err)
	}
	if strings.Contains(string(answer), "made-up") {
		return fmt.Errorf("the answer to a request with an unknown name holds a value of the request (status %d)", res.StatusCode)
	}
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(string(answer), `"invalid_argument"`) || !strings.Contains(string(answer), `"`+ReasonUnknownName+`"`) {
		return fmt.Errorf("a request with an unknown name: status %d, want 400, invalid_argument and the reason %s: %s", res.StatusCode, ReasonUnknownName, answer)
	}
	return nil
}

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
