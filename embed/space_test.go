package embed_test

import (
	"testing"

	"atoom.id/embed"
)

// The names of made-up models, computed apart from the code (printf of the seven fields, then sha256sum). A change of one of them
// renames the space of every host: it is a break that no release may make.
func TestTheNameOfASpaceIsPinned(t *testing.T) {
	for want, m := range map[string]embed.Model{
		// 15:made-up/model-a2:r13:cls4:10242:l20:0:
		"emb1-e0f9de6e68f99a75": {Name: "made-up/model-a", Revision: "r1", Pooling: "cls", Dimensions: 1024},
		// 15:made-up/model-a2:r14:mean3:7682:l27:query: 9:passage:
		"emb1-7614e387e674f1e1": {
			Name: "made-up/model-a", Revision: "r1", Pooling: "mean", Dimensions: 768, QuestionPrefix: "query: ",
			DocumentPrefix: "passage: ",
		},
		// Lengths are in bytes: 15:made-up/modèle0:4:last1:42:l214:вопрос: 0:
		"emb1-1800504fcff0514c": {Name: "made-up/modèle", Pooling: "last", Dimensions: 4, QuestionPrefix: "вопрос: "},
	} {
		if got := embed.SpaceName(m); got != want {
			t.Errorf("%+v: %s, want %s", m, got, want)
		}
	}
}

// Every field is in the name, and none runs into the next.
func TestEveryFieldChangesTheName(t *testing.T) {
	base := embed.Model{Name: "n", Revision: "r", Pooling: "p", Dimensions: 8, QuestionPrefix: "q", DocumentPrefix: "d"}
	seen := map[string]bool{embed.SpaceName(base): true}
	for i, change := range []func(*embed.Model){
		func(m *embed.Model) { m.Name = "other" },
		func(m *embed.Model) { m.Revision = "other" },
		func(m *embed.Model) { m.Pooling = "other" },
		func(m *embed.Model) { m.Dimensions = 9 },
		func(m *embed.Model) { m.QuestionPrefix = "other" },
		func(m *embed.Model) { m.DocumentPrefix = "other" },
		func(m *embed.Model) { m.Name, m.Revision = "nr", "" },
		func(m *embed.Model) { m.QuestionPrefix, m.DocumentPrefix = "d", "q" },
	} {
		m := base
		change(&m)
		if name := embed.SpaceName(m); seen[name] {
			t.Errorf("change %d gives a name seen before", i)
		} else {
			seen[name] = true
		}
	}
}
