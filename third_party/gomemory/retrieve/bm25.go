package retrieve

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
)

// BM25Config configures a scanning lexical retriever. Zero K1/B select 1.2/.75.
// English Porter stemming and stopword removal are enabled by default.
type BM25Config struct {
	Repository      store.Repository
	K1, B           float64
	DisableStemming bool
	KeepStopWords   bool
}

// BM25 scans the exact authorized partition; it maintains no persistent index.
type BM25 struct{ config BM25Config }

var _ memory.Retriever = (*BM25)(nil)
var _ store.TextSearcher = (*BM25)(nil)

func NewBM25(config BM25Config) (*BM25, error) {
	if config.Repository == nil {
		return nil, fmt.Errorf("%w: BM25 repository required", memory.ErrInvalid)
	}
	if config.K1 == 0 {
		config.K1 = 1.2
	}
	if config.B == 0 {
		config.B = .75
	}
	if math.IsNaN(config.K1) || math.IsInf(config.K1, 0) || config.K1 <= 0 || math.IsNaN(config.B) || math.IsInf(config.B, 0) || config.B < 0 || config.B > 1 {
		return nil, fmt.Errorf("%w: invalid BM25 parameters", memory.ErrInvalid)
	}
	return &BM25{config: config}, nil
}
func (b *BM25) tokens(text string) []string {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	out := make([]string, 0, len(words))
	for _, word := range words {
		if !b.config.KeepStopWords && englishStopWords[word] {
			continue
		}
		if !b.config.DisableStemming {
			word = porter(word)
		}
		out = append(out, word)
	}
	return out
}

// RetrieveRelatedBatch ranks many query memories against one frozen corpus pass.
// It preserves SearchText's scoring and deterministic tie order while tokenizing
// the corpus only once. Intended for offline graph construction.
func (b *BM25) RetrieveRelatedBatch(ctx context.Context, partition memory.Partition, records, queries []memory.Memory, limit int) ([][]memory.Candidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := partition.Validate(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, fmt.Errorf("%w: positive batch BM25 limit required", memory.ErrInvalid)
	}
	type document struct {
		record memory.Memory
		counts map[string]int
		length int
	}
	docs := make([]document, 0, len(records))
	df := map[string]int{}
	postings := map[string][]int{}
	seen := map[memory.MemoryRef]bool{}
	total := 0
	now := time.Now()
	for _, record := range records {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if record.Ref.Partition != partition || record.Ref.Validate() != nil || record.Version == 0 || seen[record.Ref] {
			return nil, fmt.Errorf("%w: invalid BM25 batch corpus snapshot", memory.ErrInvalid)
		}
		seen[record.Ref] = true
		if !record.VisibleAt(now) {
			continue
		}
		words := b.tokens(record.Content)
		if len(words) == 0 {
			continue
		}
		counts := make(map[string]int, len(words))
		for _, word := range words {
			counts[word]++
		}
		index := len(docs)
		docs = append(docs, document{record, counts, len(words)})
		total += len(words)
		for term := range counts {
			df[term]++
			postings[term] = append(postings[term], index)
		}
	}
	out := make([][]memory.Candidate, len(queries))
	if len(docs) == 0 {
		return out, ctx.Err()
	}
	avg := float64(total) / float64(len(docs))
	type scored struct {
		index int
		score float64
	}
	for qi, query := range queries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if query.Ref.Partition != partition || query.Ref.Validate() != nil || query.Version == 0 {
			return nil, fmt.Errorf("%w: invalid BM25 batch query snapshot", memory.ErrInvalid)
		}
		terms := []string{}
		seenTerm := map[string]bool{}
		for _, term := range b.tokens(query.Content) {
			if !seenTerm[term] {
				seenTerm[term] = true
				terms = append(terms, term)
			}
		}
		scores := map[int]float64{}
		for _, term := range terms {
			posting := postings[term]
			if len(posting) == 0 {
				continue
			}
			idf := math.Log(1 + (float64(len(docs))-float64(df[term])+0.5)/(float64(df[term])+0.5))
			for _, index := range posting {
				doc := docs[index]
				freq := float64(doc.counts[term])
				norm := b.config.K1 * (1 - b.config.B + b.config.B*float64(doc.length)/avg)
				scores[index] += idf * freq * (b.config.K1 + 1) / (freq + norm)
			}
		}
		ranked := make([]scored, 0, len(scores))
		for index, value := range scores {
			if value > 0 {
				ranked = append(ranked, scored{index, value})
			}
		}
		sort.Slice(ranked, func(i, j int) bool {
			if ranked[i].score != ranked[j].score {
				return ranked[i].score > ranked[j].score
			}
			return lessMemory(docs[ranked[i].index].record, docs[ranked[j].index].record)
		})
		for _, item := range ranked[:min(limit, len(ranked))] {
			m := docs[item.index].record.Clone()
			out[qi] = append(out[qi], memory.Candidate{Memory: m, Channel: "text", RawScore: item.score, Explanation: "raw lexical score; authoritative version verified"})
		}
	}
	return out, ctx.Err()
}

func (b *BM25) Retrieve(ctx context.Context, req memory.RetrieveRequest) ([]memory.Candidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	text, err := NewText(TextConfig{Index: b, Reader: b.config.Repository})
	if err != nil {
		return nil, err
	}
	return text.Retrieve(ctx, req)
}

func (b *BM25) SearchText(ctx context.Context, query store.TextQuery) ([]store.Hit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := query.Partition.Validate(); err != nil {
		return nil, err
	}
	queryTokens := b.tokens(query.Text)
	if query.Limit <= 0 || strings.TrimSpace(query.Text) == "" {
		return nil, fmt.Errorf("%w: positive BM25 limit and tokenizable query required", memory.ErrInvalid)
	}
	if len(queryTokens) == 0 {
		return nil, ctx.Err()
	}
	terms := make([]string, 0, len(queryTokens))
	unique := make(map[string]bool)
	for _, term := range queryTokens {
		if !unique[term] {
			terms = append(terms, term)
			unique[term] = true
		}
	}
	records, listErr := b.config.Repository.List(ctx, query.Partition)
	var failures []error
	if listErr != nil {
		failures = append(failures, listErr)
	}
	type document struct {
		record memory.Memory
		counts map[string]int
		length int
	}
	documents := make([]document, 0, len(records))
	frequencies := make(map[string]int)
	seen := make(map[memory.MemoryRef]bool)
	totalLength := 0
	now := time.Now()
	for _, record := range records {
		if err := ctx.Err(); err != nil {
			return nil, errors.Join(append(failures, err)...)
		}
		if record.Ref.Partition != query.Partition || record.Ref.Validate() != nil || record.Version == 0 {
			failures = append(failures, fmt.Errorf("%w: invalid or foreign BM25 corpus snapshot", memory.ErrInvalid))
			continue
		}
		if !record.VisibleAt(now) {
			continue
		}
		if seen[record.Ref] {
			failures = append(failures, fmt.Errorf("%w: duplicate BM25 corpus reference", memory.ErrInvalid))
			continue
		}
		seen[record.Ref] = true
		words := b.tokens(record.Content)
		if len(words) == 0 {
			continue
		}
		counts := make(map[string]int)
		for _, word := range words {
			counts[word]++
		}
		for _, term := range terms {
			if counts[term] > 0 {
				frequencies[term]++
			}
		}
		documents = append(documents, document{record: record, counts: counts, length: len(words)})
		totalLength += len(words)
	}
	type scored struct {
		record memory.Memory
		score  float64
	}
	results := make([]scored, 0)
	if len(documents) > 0 {
		average := float64(totalLength) / float64(len(documents))
		for _, document := range documents {
			if err := ctx.Err(); err != nil {
				return nil, errors.Join(append(failures, err)...)
			}
			score := 0.0
			for _, term := range terms {
				frequency := float64(document.counts[term])
				if frequency == 0 {
					continue
				}
				df := float64(frequencies[term])
				idf := math.Log(1 + (float64(len(documents))-df+0.5)/(df+0.5))
				normalization := b.config.K1 * (1 - b.config.B + b.config.B*float64(document.length)/average)
				score += idf * frequency * (b.config.K1 + 1) / (frequency + normalization)
			}
			if score > 0 {
				results = append(results, scored{record: document.record, score: score})
			}
		}
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].score != results[j].score {
			return results[i].score > results[j].score
		}
		return lessMemory(results[i].record, results[j].record)
	})
	hits := make([]store.Hit, 0, min(query.Limit, len(results)))
	for _, result := range results[:min(query.Limit, len(results))] {
		hits = append(hits, store.Hit{Snapshot: memory.VersionedRef{Ref: result.record.Ref, Version: result.record.Version}, Score: result.score})
	}
	if err := ctx.Err(); err != nil {
		failures = append(failures, err)
	}
	return hits, errors.Join(failures...)
}

// Prefer source identity and content so append-generated random IDs do not
// determine otherwise tied benchmark results. Ref.ID is the final fallback.
func lessMemory(a, b memory.Memory) bool {
	sourceID := func(record memory.Memory) string {
		if len(record.Sources) > 0 && record.Sources[0].ID != "" {
			return record.Sources[0].ID
		}
		return record.Ref.ID
	}
	if left, right := sourceID(a), sourceID(b); left != right {
		return left < right
	}
	if a.Content != b.Content {
		return a.Content < b.Content
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	return a.Ref.ID < b.Ref.ID
}
