package policy

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go"
	"github.com/cedar-policy/cedar-go/types"

	sourcev1alpha1 "atoom.id/source/gen/atoom/source/v1alpha1"
)

// ownSchemaVectors is testdata/own-schema.json, which the Rust crate runs too.
type ownSchemaVectors struct {
	Schema  string `json:"schema"`
	Refused []struct {
		Policy string `json:"policy"`
		Reads  string `json:"reads"`
	} `json:"refused"`
	Loaded  []string `json:"loaded"`
	Answers struct {
		Policies map[string]string `json:"policies"`
		Cases    []struct {
			Folder string `json:"folder"`
			Allow  bool   `json:"allow"`
			Answer string `json:"answer"`
		} `json:"cases"`
	} `json:"answers"`
}

// own reads the vectors: a program with people and programs that read folders of a source.
func own(t testing.TB) (v ownSchemaVectors) {
	t.Helper()
	readJSON(t, "testdata/own-schema.json", &v)
	return v
}

func rules(t *testing.T, policies map[string]string) *Bundle {
	t.Helper()
	return &Bundle{Policies: policies, Templates: map[string]string{}}
}

func TestCompileWithRefusesAFieldThatTheProgramDoesNotProvide(t *testing.T) {
	v := own(t)
	if len(v.Refused) < 20 {
		t.Fatalf("only %d cases", len(v.Refused))
	}
	for _, c := range v.Refused {
		_, err := CompileWith(rules(t, map[string]string{"fine": `permit (principal, action, resource);`, "rule": c.Policy}), v.Schema)
		var f *Fault
		if !errors.As(err, &f) || f.Class != ClassValidation || f.ID != "rule" || f.Rule != "reads or tests "+c.Reads+", which the program does not provide" {
			t.Errorf("%s\n  got  %v\n  want %s", c.Policy, err, c.Reads)
		}
	}
}

func TestCompileWithLoadsWhatTheProgramProvides(t *testing.T) {
	v := own(t)
	long := `forbid (principal, action, resource) when { ` + strings.Repeat(`context.hour == 1 || `, 5000) + `false };`
	for _, text := range append(v.Loaded, long) {
		if _, err := CompileWith(rules(t, map[string]string{"rule": text}), v.Schema); err != nil {
			t.Errorf("%.120s: %v", text, err)
		}
	}
}

// What strict validation refuses stays its own fault, and names no field: here the head names a type that is not declared.
func TestCompileWithLeavesTheRestToValidation(t *testing.T) {
	_, err := CompileWith(rules(t, map[string]string{"rule": `forbid (principal is Nobody, action, resource) when { principal has x };`}), own(t).Schema)
	var f *Fault
	if !errors.As(err, &f) || f.Class != ClassValidation || !strings.Contains(f.Rule, "strict validation") {
		t.Fatalf("got %v", err)
	}
	if _, err := CompileWith(rules(t, nil), "entity {"); !errors.As(err, &f) || f.Class != ClassSchema {
		t.Fatalf("a bad schema of the program: %v", err)
	}
}

// Without the option such a policy loads and forbids nothing: the reason for the option. It fails when Compile learns to refuse it.
func TestCompileLoadsAForbidOnAFieldThatOnlyTheFileDeclares(t *testing.T) {
	const forbid = `forbid (principal, action, resource) when { context has secret && context.secret };`
	file := strings.Replace(own(t).Schema, "client?: String", "client?: String, secret?: Bool", 1)
	b := rules(t, map[string]string{"all": `permit (principal, action, resource);`, "secret": forbid})
	b.Schema = file
	set, err := Compile(b)
	if err != nil {
		t.Fatal(err)
	}
	if d, err := set.Decide(readBy("a", "f")); err != nil || !d.Allow {
		t.Fatalf("%+v, %v", d, err)
	}
	if _, err := CompileWith(b, own(t).Schema); err == nil {
		t.Fatal("the same rule loaded beside the program's own schema")
	}
}

func TestParseRules(t *testing.T) {
	for payload, ok := range map[string]bool{
		`{"policies":{}}`:                          true,
		`{"schema":"entity Other;","policies":{}}`: true,
		`{"schema":1,"policies":{}}`:               false,
		`{"schema":""}`:                            false,
		`{"policies":{},"fields":{}}`:              false,
	} {
		if _, err := ParseRules([]byte(payload)); (err == nil) != ok {
			t.Errorf("%s: %v", payload, err)
		}
	}
	if _, err := ParseBundle([]byte(`{"policies":{}}`)); err == nil {
		t.Error("ParseBundle took a payload without a schema")
	}
}

func user(id string) types.EntityUID { return types.NewEntityUID("User", types.String(id)) }

func folder(id string) types.EntityUID { return types.NewEntityUID("Folder", types.String(id)) }

func readBy(who, what string) Request {
	return Request{
		Principal: user(who), Action: types.NewEntityUID("Action", "read"), Resource: folder(what),
		Context: types.NewRecord(types.RecordMap{"hour": types.Long(9)}),
		Entities: types.EntityMap{
			user(who): {UID: user(who), Attributes: types.NewRecord(types.RecordMap{"email": types.String(who)})},
			folder(what): {UID: folder(what), Parents: types.NewEntityUIDSet(types.NewEntityUID("Source", "mail")),
				Attributes: types.NewRecord(types.RecordMap{"name": types.String(what), "owner": user(who)})},
		},
	}
}

func TestAnswers(t *testing.T) {
	v := own(t)
	set, err := CompileWith(rules(t, v.Answers.Policies), v.Schema)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Answers.Cases) < 6 {
		t.Fatalf("only %d cases", len(v.Answers.Cases))
	}
	for _, c := range v.Answers.Cases {
		d, err := set.Decide(readBy("a", c.Folder))
		if err != nil || d.Allow != c.Allow || d.Answer.String() != c.Answer {
			t.Errorf("%s: %+v, %v; want %+v", c.Folder, d, err, c)
		}
	}
	r := readBy("a", "open")
	r.Context = types.Record{}
	if d, err := set.Decide(r); err == nil || d.Answer != Forbidden {
		t.Errorf("a request that does not fit: %+v, %v", d, err)
	}
	if (Decision{}).Answer != Forbidden {
		t.Error("the zero value is not Forbidden")
	}
}

// A thing in no folder is asked for with its source: the resource of another type of the same action.
func TestASourceWithoutAFolder(t *testing.T) {
	set, err := CompileWith(rules(t, map[string]string{"mail": `permit (principal, action, resource in Source::"mail");`}), own(t).Schema)
	if err != nil {
		t.Fatal(err)
	}
	r := readBy("a", "x")
	r.Resource = types.NewEntityUID("Source", "mail")
	if d, err := set.Decide(r); err != nil || d.Answer != Allowed {
		t.Errorf("%+v, %v", d, err)
	}
}

func TestLoaderWithTheProgramsSchema(t *testing.T) {
	src := newFakeSource(sourcev1alpha1.Watch_NONE)
	good := []byte(`{"policies":{"all":"permit (principal, action, resource);"}}`)
	src.set(good)
	opts := Options{Source: src.client(t), Schema: own(t).Schema}
	l, err := New(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if since, why := l.Behind(); !since.IsZero() || why != nil {
		t.Fatalf("behind at the start: %v, %v", since, why)
	}
	src.set([]byte(`{"policies":{"no":"forbid (principal, action, resource) when { context has extra };"}}`))
	if out := l.Reload(t.Context()); out.Result != Rejected || !strings.Contains(out.Err.Error(), "no: reads or tests context.extra") {
		t.Fatalf("%+v", out)
	}
	since, why := l.Behind()
	if since.IsZero() || why == nil {
		t.Fatal("a refused document, and the loader does not say so")
	}
	src.setDown(true)
	l.Reload(t.Context())
	if again, why := l.Behind(); !again.Equal(since) || !strings.Contains(why.Error(), "read") {
		t.Fatalf("the time of the first failure moved, or the reason is old: %v, %v", again, why)
	}
	src.setDown(false)
	src.set(good) // Back to the one in force: Unchanged, and in step again.
	if out := l.Reload(t.Context()); out.Result != Unchanged {
		t.Fatalf("%+v", out)
	}
	if since, why := l.Behind(); !since.IsZero() || why != nil {
		t.Fatalf("still behind: %v, %v", since, why)
	}
	opts.Schema = "entity {"
	if _, err := New(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "Options.Schema") {
		t.Fatalf("a bad schema of the program: %v", err)
	}
}

// BenchmarkFolders is one search: 50 rules, 800 folders, one answer each.
func BenchmarkFolders(b *testing.B) {
	policies := map[string]string{"mine": `permit (principal, action, resource) when { resource has owner && resource.owner == principal };`}
	for i := range 49 {
		policies[fmt.Sprintf("r%d", i)] = fmt.Sprintf(`forbid (principal, action == Action::"read", resource == Folder::"x%d") when { context.hour > 8 };`, i)
	}
	set, err := CompileWith(&Bundle{Policies: policies}, own(b).Schema)
	if err != nil {
		b.Fatal(err)
	}
	reqs := make([]Request, 800)
	for i := range reqs {
		reqs[i] = readBy("a", fmt.Sprintf("f%d", i))
	}
	b.Run("decide", func(b *testing.B) {
		for b.Loop() {
			for _, r := range reqs {
				if d, err := set.Decide(r); err != nil || d.Answer != Allowed {
					b.Fatal(d, err)
				}
			}
		}
	})
	b.Run("engine", func(b *testing.B) {
		for b.Loop() {
			for _, r := range reqs {
				cedar.Authorize(set.policies, r.Entities, cedar.Request{Principal: r.Principal, Action: r.Action, Resource: r.Resource, Context: r.Context})
			}
		}
	})
}

// The example of docs/names.md loads and does what the page says.
func TestTheNamesPage(t *testing.T) {
	page, err := os.ReadFile("docs/names.md")
	if err != nil {
		t.Fatal(err)
	}
	blocks := strings.Split(string(page), "```")
	schema, policies := strings.TrimPrefix(blocks[1], "cedar"), strings.TrimPrefix(blocks[3], "cedar")
	permit, forbid, _ := strings.Cut(policies, "forbid")
	set, err := CompileWith(rules(t, map[string]string{"family": permit, "agents": "forbid" + forbid}), schema)
	if err != nil {
		t.Fatal(err)
	}
	family := types.NewEntityUID("Group", "family")
	ask := func(action string, ctx types.RecordMap) Answer {
		d, err := set.Decide(Request{Principal: user("a"), Action: types.NewEntityUID("Action", types.String(action)), Resource: folder("f"),
			Context: types.NewRecord(ctx), Entities: types.EntityMap{
				user("a"): {UID: user("a"), Parents: types.NewEntityUIDSet(family), Attributes: types.NewRecord(types.RecordMap{"issuer": types.String("i")})},
			}})
		if err != nil {
			t.Fatal(err)
		}
		return d.Answer
	}
	agent := types.RecordMap{"client": types.String("agent")}
	if ask("change", nil) != Allowed || ask("read", agent) != Allowed || ask("change", agent) != Forbidden {
		t.Fatal("the example does not do what the page says")
	}
}
