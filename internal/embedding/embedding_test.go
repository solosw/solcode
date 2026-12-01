package embedding

import (
	"math"
	"testing"

	"github.com/solosw/solcode/internal/config"
)

func TestTruncateAndNormalize(t *testing.T) {
	v := []float32{3, 4}
	got := truncateAndNormalize(v, 0)
	if math.Abs(float64(got[0])-0.6) > 1e-5 || math.Abs(float64(got[1])-0.8) > 1e-5 {
		t.Fatalf("got %v", got)
	}
	if v[0] != 3 {
		t.Fatalf("input mutated: %v", v)
	}
	long := []float32{1, 0, 0, 0}
	got = truncateAndNormalize(long, 2)
	if len(got) != 2 {
		t.Fatalf("len=%d", len(got))
	}
	if math.Abs(float64(got[0])-1) > 1e-5 {
		t.Fatalf("got %v", got)
	}
}

func TestResolveDefaultGGUFPath(t *testing.T) {
	got := resolveDefaultGGUFPath("embeddinggemma-2-BF16.gguf")
	want := config.LocalModelPath("embeddinggemma-2-BF16.gguf")
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if resolveDefaultGGUFPath("") != want {
		t.Fatal("wrong default model")
	}

}
