package retrieve

import (
	"context"
	"errors"
	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
	"math"
	"reflect"
	"testing"
)

func TestPorterPublishedStepExamples(t *testing.T) {
	cases := map[string]string{
		"caresses": "caress", "ponies": "poni", "ties": "ti", "caress": "caress", "cats": "cat",
		"feed": "feed", "agreed": "agre", "plastered": "plaster", "bled": "bled", "motoring": "motor", "sing": "sing",
		"conflated": "conflat", "troubled": "troubl", "sized": "size", "hopping": "hop", "tanned": "tan", "falling": "fall", "hissing": "hiss", "fizzed": "fizz", "failing": "fail", "filing": "file",
		"happy": "happi", "sky": "sky", "relational": "relat", "conditional": "condit", "rational": "ration", "valenci": "valenc", "hesitanci": "hesit", "digitizer": "digit", "conformabli": "conform", "radicalli": "radic", "differentli": "differ", "vileli": "vile", "analogousli": "analog", "vietnamization": "vietnam", "predication": "predic", "operator": "oper", "feudalism": "feudal", "decisiveness": "decis", "hopefulness": "hope", "callousness": "callous", "formaliti": "formal", "sensitiviti": "sensit", "sensibiliti": "sensibl",
		"triplicate": "triplic", "formative": "form", "formalize": "formal", "electriciti": "electr", "electrical": "electr", "hopeful": "hope", "goodness": "good",
		"revival": "reviv", "allowance": "allow", "inference": "infer", "airliner": "airlin", "gyroscopic": "gyroscop", "adjustable": "adjust", "defensible": "defens", "irritant": "irrit", "replacement": "replac", "adjustment": "adjust", "dependent": "depend", "adoption": "adopt", "homologou": "homolog", "communism": "commun", "activate": "activ", "angulariti": "angular", "homologous": "homolog", "effective": "effect", "bowdlerize": "bowdler",
		"probate": "probat", "rate": "rate", "cease": "ceas", "controll": "control", "roll": "roll",
		"camped": "camp", "camping": "camp", "camps": "camp", "researching": "research", "Café": "Café", "露营": "露营",
	}
	for word, want := range cases {
		if got := porter(word); got != want {
			t.Errorf("porter(%q)=%q want %q", word, got, want)
		}
	}
}
func TestBM25EnglishAnalysisRecoversCampedAndPreservesNegation(t *testing.T) {
	docs := []memory.Memory{record("evidence", "D1:1", "Melanie enjoyed camping in mountains"), record("noise", "D2:1", "Where has Melanie been")}
	b := bm25(t, func(context.Context, memory.Partition) ([]memory.Memory, error) { return docs, nil })
	got, err := b.Retrieve(context.Background(), memory.RetrieveRequest{Query: memory.Query{Scope: partition().Scope, Text: "Where has Melanie camped?", Limit: 1}, Layer: partition().Layer})
	if err != nil || len(got) != 1 || got[0].Memory.Ref.ID != "evidence" {
		t.Fatalf("stemming/stops failed: %+v %v", got, err)
	}
	if got := b.tokens("where has the camping not"); !reflect.DeepEqual(got, []string{"camp", "not"}) {
		t.Fatalf("analysis: %v", got)
	}
	plain, err := NewBM25(BM25Config{Repository: b.config.Repository, DisableStemming: true, KeepStopWords: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := plain.tokens("Where CAMPING"); !reflect.DeepEqual(got, []string{"where", "camping"}) {
		t.Fatalf("explicit legacy analysis: %v", got)
	}
	for _, query := range []string{"the and where", "!!!"} {
		hits, err := b.SearchText(context.Background(), store.TextQuery{Partition: partition(), Text: query, Limit: 10})
		if len(hits) != 0 || err != nil {
			t.Fatalf("empty analyzed query must safely return no hits: %+v %v", hits, err)
		}
	}
	for _, cfg := range []BM25Config{{Repository: b.config.Repository, K1: -1}, {Repository: b.config.Repository, K1: math.Inf(1)}, {Repository: b.config.Repository, B: math.NaN()}, {Repository: b.config.Repository, B: 1.1}} {
		if _, err := NewBM25(cfg); !errors.Is(err, memory.ErrInvalid) {
			t.Fatalf("invalid config: %+v %v", cfg, err)
		}
	}
}
