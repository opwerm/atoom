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

// ownSchema is what a program brings: people and programs that read folders of a source.
const ownSchema = `
type Address = { street: String, notes?: { text: String } };
entity Group;
entity User in [Group] { email: String, home?: Address, boss?: User } tags String;
entity Program in [Group] { site: String };
entity Source;
entity Folder in [Source] { name: String, owner: User };
action any;
action read, count in [any] appliesTo { principal: [User, Program], resource: [Folder, Source], context: { hour: Long, client?: String } };
action write in [any] appliesTo { principal: [User], resource: [Folder], context: { hour: Long, reason: String } };
`

func rules(t *testing.T, policies map[string]string) *Bundle {
	t.Helper()
	return &Bundle{Policies: policies, Templates: map[string]string{}}
}

func TestCompileWithRefusesAFieldThatTheProgramDoesNotProvide(t *testing.T) {
	const all = `forbid (principal, action, resource) when { `
	for _, c := range []struct{ text, what string }{
		{all + `context has extra };`, "context.extra"},
		{all + `context has extra && context.extra == "x" };`, "context.extra"},
		{all + `context.extra == "x" };`, "context.extra"},
		{all + `principal has extra };`, "principal.extra"},
		{all + `resource has extra };`, "resource.extra"},
		{all + `context.hour == 1 || !(context has extra) };`, "context.extra"},
		{all + `if context has extra then true else false };`, "context.extra"},
		{all + `[1, 2].contains(if context has extra then 1 else 3) };`, "context.extra"},
		{`permit (principal, action, resource) unless { context has extra };`, "context.extra"},
		{`permit (principal, action, resource) when { true } unless { context has extra };`, "context.extra"},
		// Nested, through a record and through an entity.
		{all + `principal has home && principal.home has town };`, "principal.home.town"},
		{all + `principal has home.notes.author };`, "principal.home.notes.author"},
		{all + `resource has owner.age };`, "resource.owner.age"},
		// The head names who and what it is about: only User has an email, only write has a reason.
		{`forbid (principal is Program, action, resource) when { principal has email };`, "principal.email"},
		{`forbid (principal == Program::"p", action, resource) when { principal has email };`, "principal.email"},
		{`forbid (principal is Program in Group::"g", action, resource) when { principal has email };`, "principal.email"},
		{`forbid (principal, action, resource is Source) when { resource has name };`, "resource.name"},
		{`forbid (principal, action == Action::"read", resource) when { context has reason };`, "context.reason"},
		{`forbid (principal, action in [Action::"read", Action::"count"], resource) when { context has reason };`, "context.reason"},
		// No action that takes a Program has a reason.
		{`forbid (principal is Program, action in Action::"any", resource) when { context has reason };`, "context.reason"},
		// A tag, also where the schema declares tags.
		{all + `principal is User && principal.hasTag("x") };`, "a tag"},
		{all + `principal is User && principal.hasTag("x") && principal.getTag("x") == "y" };`, "a tag"},
		{all + `User::"boss" has email };`, "the field email of something other than principal, resource or context"},
	} {
		_, err := CompileWith(rules(t, map[string]string{"fine": `permit (principal, action, resource);`, "rule": c.text}), ownSchema)
		var f *Fault
		if !errors.As(err, &f) || f.Class != ClassValidation || f.ID != "rule" || f.Rule != "reads or tests "+c.what+", which the program does not provide" {
			t.Errorf("%s\n  got  %v\n  want %s", c.text, err, c.what)
		}
	}
}

func TestCompileWithLoadsWhatTheProgramProvides(t *testing.T) {
	const all = `forbid (principal, action, resource) when { `
	for _, text := range []string{
		`permit (principal, action, resource);`,
		all + `context.hour == 1 };`,
		all + `context has client && context.client == "x" };`,
		all + `principal has email && principal.email == "x" };`, // One of the two types has it.
		`forbid (principal in Group::"g", action, resource) when { principal has email };`,
		`forbid (principal is User, action in Action::"any", resource) when { context has reason };`,
		`forbid (principal, action == Action::"write", resource) when { context.reason == "x" };`,
		`forbid (principal is User, action, resource) when { principal has home.notes.text && principal.home.notes.text == "x" };`,
		`forbid (principal is User, action, resource is Folder) when { resource.owner == principal && resource.owner.email like "x*" };`,
		`forbid (principal is User, action, resource) when { principal has boss.boss.boss.email };`,
		// An annotation, a text and a record are not reads.
		`@getTag("x") forbid (principal, action, resource) when { {extra: "context.extra"} == {extra: "has extra"} };`,
		all + strings.Repeat(`context.hour == 1 || `, 5000) + `false };`,
	} {
		if _, err := CompileWith(rules(t, map[string]string{"rule": text}), ownSchema); err != nil {
			t.Errorf("%.120s: %v", text, err)
		}
	}
}

// What strict validation refuses stays its own fault, and names no field: here the head names a type that is not declared.
func TestCompileWithLeavesTheRestToValidation(t *testing.T) {
	_, err := CompileWith(rules(t, map[string]string{"rule": `forbid (principal is Nobody, action, resource) when { principal has x };`}), ownSchema)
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
	file := strings.Replace(ownSchema, "client?: String", "client?: String, secret?: Bool", 1)
	b := rules(t, map[string]string{"all": `permit (principal, action, resource);`, "secret": forbid})
	b.Schema = file
	set, err := Compile(b)
	if err != nil {
		t.Fatal(err)
	}
	if d, err := set.Decide(readBy("a", "f")); err != nil || !d.Allow {
		t.Fatalf("%+v, %v", d, err)
	}
	if _, err := CompileWith(b, ownSchema); err == nil {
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
	const fails = `9223372036854775807 + context.hour > 0`
	set, err := CompileWith(rules(t, map[string]string{
		"open":       `permit (principal, action, resource == Folder::"open");`,
		"both":       `permit (principal, action, resource == Folder::"both");`,
		"not-both":   `forbid (principal, action, resource == Folder::"both");`,
		"closed":     `forbid (principal, action, resource == Folder::"closed");`,
		"bad":        `permit (principal, action, resource == Folder::"bad forbid");`,
		"bad-forbid": `forbid (principal, action, resource == Folder::"bad forbid") when { ` + fails + ` };`,
		"bad-permit": `permit (principal, action, resource == Folder::"bad permit") when { ` + fails + ` };`,
	}), ownSchema)
	if err != nil {
		t.Fatal(err)
	}
	for what, want := range map[string]struct {
		allow  bool
		answer Answer
	}{
		"open":       {true, Allowed},
		"both":       {false, Forbidden},
		"closed":     {false, Forbidden},
		"new":        {false, NothingSaid},
		"bad forbid": {true, Forbidden}, // Cedar skips the forbid that failed.
		"bad permit": {false, Forbidden},
	} {
		d, err := set.Decide(readBy("a", what))
		if err != nil || d.Allow != want.allow || d.Answer != want.answer {
			t.Errorf("%s: %+v, %v; want %+v", what, d, err, want)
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
	set, err := CompileWith(rules(t, map[string]string{"mail": `permit (principal, action, resource in Source::"mail");`}), ownSchema)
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
	opts := Options{Source: src.client(t), Schema: ownSchema}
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
	set, err := CompileWith(&Bundle{Policies: policies}, ownSchema)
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
