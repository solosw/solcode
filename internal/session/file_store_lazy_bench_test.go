package session

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/contextcompression"
)

func BenchmarkFileStoreLazyLoad(b *testing.B) {
	store := NewFileStore(b.TempDir())
	saved := NewSession("large", "/project", "")
	saved.Compression = contextcompression.New()
	for i := range 640 {
		saved.Compression.Sources = append(saved.Compression.Sources, contextcompression.Entry{Ref: fmt.Sprintf("m%d", i+1), Message: sdk.NewUserMessage(sdk.NewTextBlock(strings.Repeat("x", 64<<10)))})
	}
	saved.Compression.Blocks = []contextcompression.Block{{Ref: "b1", Summary: "summary"}}
	saved.Compression.Active = []string{"b1"}
	saved.Messages, _ = saved.Compression.Messages()
	if err := store.Save(b.Context(), saved); err != nil {
		b.Fatal(err)
	}
	b.Run("Eager", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			data, e := os.ReadFile(store.pathFor("large"))
			if e != nil {
				b.Fatal(e)
			}
			var loaded Session
			if e := json.Unmarshal(data, &loaded); e != nil {
				b.Fatal(e)
			}
		}
	})
	b.Run("Lazy", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if _, e := store.Load(b.Context(), "large"); e != nil {
				b.Fatal(e)
			}
		}
	})
	b.Run("Summary", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if _, e := store.ListSummaries(b.Context()); e != nil {
				b.Fatal(e)
			}
		}
	})
}
