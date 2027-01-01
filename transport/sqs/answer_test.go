package sqs_test

// An answer to SendMessage that does not show that the message is stored is not success: over the fake, and through the real AWS SDK client
// against a server that answers with status 200 and what the test says, with no container.

import (
	"context"
	"crypto/md5" //nolint:gosec // SQS's checksum of a body as it travels, not a security function
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/aws/aws-sdk-go-v2/aws"
	awssqs "github.com/aws/aws-sdk-go-v2/service/sqs"
	"google.golang.org/protobuf/proto"

	transportv1alpha1 "atoom.id/transport/gen/atoom/transport/v1alpha1"
	"atoom.id/transport/sqs"
	"atoom.id/transport/sqs/internal/sqsfake"
)

const wrongMD5 = "00000000000000000000000000000000"

func TestAnAnswerWithoutProofOfTheMessageIsNotSuccess(t *testing.T) {
	for name, alter := range map[string]func(*awssqs.SendMessageOutput){
		"an empty answer":     func(o *awssqs.SendMessageOutput) { *o = awssqs.SendMessageOutput{} },
		"no message id":       func(o *awssqs.SendMessageOutput) { o.MessageId = nil },
		"an empty message id": func(o *awssqs.SendMessageOutput) { o.MessageId = aws.String("") },
		"no MD5":              func(o *awssqs.SendMessageOutput) { o.MD5OfMessageBody = nil },
		"an empty MD5":        func(o *awssqs.SendMessageOutput) { o.MD5OfMessageBody = aws.String("") },
		"a wrong MD5":         func(o *awssqs.SendMessageOutput) { o.MD5OfMessageBody = aws.String(wrongMD5) },
	} {
		t.Run(name, func(t *testing.T) {
			f := sqsfake.New()
			c, _ := mount(t, fakeOpts(f))
			f.AlterSendAnswer(alter)
			_, err := c.Emit(context.Background(), connect.NewRequest(&transportv1alpha1.EmitRequest{Message: msg("a")}))
			wantRefusal(t, err, connect.CodeUnavailable, "engine", "")
			// The caller tries again with the same id: the queue has the message once.
			f.AlterSendAnswer(nil)
			emit(t, c, msg("a"))
			if f.Len() != 1 {
				t.Fatalf("%d messages after the emit made again", f.Len())
			}
		})
	}
}

func TestAnAnswerOfTheServerIsJudgedThroughTheAWSClient(t *testing.T) {
	raw, err := proto.Marshal(msg("a"))
	if err != nil {
		t.Fatal(err)
	}
	body := base64.StdEncoding.EncodeToString(raw)
	sum := md5.Sum([]byte(body)) //nolint:gosec // see the import
	right := hex.EncodeToString(sum[:])
	const id = "6f1c2a9e-answered-message-id"
	for name, tc := range map[string]struct {
		answer string
		ok     bool
	}{
		"an empty object":         {`{}`, false},
		"a message id and no MD5": {`{"MessageId":"` + id + `"}`, false},
		"an MD5 and no id":        {`{"MD5OfMessageBody":"` + right + `"}`, false},
		"a wrong MD5":             {`{"MessageId":"` + id + `","MD5OfMessageBody":"` + wrongMD5 + `"}`, false},
		"all right":               {`{"MessageId":"` + id + `","MD5OfMessageBody":"` + right + `"}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/x-amz-json-1.0")
				_, _ = io.WriteString(w, tc.answer)
			}))
			t.Cleanup(server.Close)
			client := awssqs.New(awssqs.Options{
				Region:       "us-east-1",
				BaseEndpoint: aws.String(server.URL),
				Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
					return aws.Credentials{AccessKeyID: "local", SecretAccessKey: "local"}, nil
				}),
				RetryMaxAttempts: 1,
			})
			lines := &logRecorder{}
			c, _ := mount(t, sqs.Options{SQS: client, QueueURL: sqsfake.QueueURL, Emitter: "test@host", Logger: slog.New(lines)})
			_, err := c.Emit(context.Background(), connect.NewRequest(&transportv1alpha1.EmitRequest{Message: msg("a")}))
			if tc.ok {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			wantRefusal(t, err, connect.CodeUnavailable, "engine", "")
			line := lines.line(t, "SQS failed")
			wantLine(t, line, slog.LevelError, "call", "err")
			// Neither the refusal nor the log names the message, its body or the queue.
			said := err.Error() + fmt.Sprint(line.attrs)
			for _, private := range []string{id, body, right, "111122223333", server.URL} {
				if strings.Contains(said, private) {
					t.Fatalf("%q is in what was said: %s", private, said)
				}
			}
		})
	}
}
