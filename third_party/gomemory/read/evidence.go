package read

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"time"
	"unicode/utf8"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
)

// EvidenceContextConfig bounds the entire rendered memory/relationship block in
// Unicode code points, including JSON overhead. Paths are admitted atomically.
type EvidenceContextConfig struct{ MaxChars, MaxNodes, AnchorCount int }
type EvidenceContext struct {
	Text        string
	Graph       *memory.Subgraph
	Chars       int
	Truncated   bool
	StopReasons []string
}

// BuildEvidenceContext packs key hits followed by whole ranked evidence chains.
// Records are re-read immediately before packing, without truncating their body.
// Rendered JSON is derived context and must not be persisted as a Memory body.
func BuildEvidenceContext(ctx context.Context, reader store.Reader, req memory.RetrieveRequest, result memory.RecallResult, c EvidenceContextConfig) (EvidenceContext, error) {
	out := EvidenceContext{Graph: &memory.Subgraph{}}
	if reader == nil || c.MaxChars < 2 || c.MaxNodes <= 0 || c.AnchorCount < 0 {
		return out, fmt.Errorf("%w: invalid evidence context budget", memory.ErrInvalid)
	}
	if err := req.Validate(); err != nil {
		return out, err
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	stop := func(reason string) {
		out.Truncated = true
		for _, old := range out.StopReasons {
			if old == reason {
				return
			}
		}
		out.StopReasons = append(out.StopReasons, reason)
	}
	g := result.Subgraph.Clone()
	if g == nil {
		g = &memory.Subgraph{}
		for _, item := range result.Candidates {
			g.Nodes = append(g.Nodes, item.Memory.Clone())
		}
	}
	p := memory.Partition{Scope: req.Scope, Layer: req.Layer}
	authoritative := map[memory.VersionedRef]memory.Memory{}
	seen := map[memory.MemoryRef]memory.Memory{}
	clean := g.Clone()
	clean.Nodes = nil
	for _, m := range g.Nodes {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if m.Ref.Validate() != nil || m.Ref.Partition != p || m.Version == 0 {
			return out, fmt.Errorf("%w: foreign evidence context node", memory.ErrInvalid)
		}
		if previous, ok := seen[m.Ref]; ok {
			if !reflect.DeepEqual(previous, m) {
				return out, fmt.Errorf("%w: conflicting evidence context nodes", memory.ErrInvalid)
			}
			continue
		}
		seen[m.Ref] = m
		current, err := reader.Get(ctx, m.Ref)
		if errors.Is(err, memory.ErrNotFound) {
			stop("records_changed")
			continue
		}
		if err != nil {
			return out, err
		}
		if current.Ref != m.Ref || current.Version != m.Version || !current.VisibleAt(time.Now()) {
			stop("records_changed")
			continue
		}
		if !reflect.DeepEqual(current, m) {
			return out, fmt.Errorf("%w: evidence context node differs from authoritative record", memory.ErrInvalid)
		}
		v := memory.VersionedRef{Ref: m.Ref, Version: m.Version}
		authoritative[v] = current.Clone()
		clean.Nodes = append(clean.Nodes, current.Clone())
	}
	clean = clean.Filter(req.Scope, func(layer string) bool { return layer == req.Layer })
	if len(clean.Nodes) < len(authoritative) {
		stop("records_changed")
	}
	authoritative = map[memory.VersionedRef]memory.Memory{}
	for _, m := range clean.Nodes {
		authoritative[memory.VersionedRef{Ref: m.Ref, Version: m.Version}] = m
	}
	eligible := map[memory.VersionedRef]bool{}
	for _, item := range result.Candidates {
		m := item.Memory
		v := memory.VersionedRef{Ref: m.Ref, Version: m.Version}
		if m.Ref.Validate() != nil || m.Ref.Partition != p || m.Version == 0 {
			return out, fmt.Errorf("%w: foreign context candidate", memory.ErrInvalid)
		}
		if old, ok := seen[m.Ref]; !ok || !reflect.DeepEqual(old, m) {
			return out, fmt.Errorf("%w: context candidate snapshot mismatch", memory.ErrInvalid)
		}
		if _, ok := authoritative[v]; ok {
			eligible[v] = true
		}
	}
	best := map[memory.VersionedRef]memory.GraphPath{}
	for _, path := range clean.Paths {
		if path.Scored && (math.IsNaN(path.Score) || math.IsInf(path.Score, 0)) {
			return out, fmt.Errorf("%w: nonfinite evidence path score", memory.ErrInvalid)
		}
		end := path.Nodes[len(path.Nodes)-1]
		if !eligible[end] {
			continue
		}
		previous, ok := best[end]
		if !ok || (path.Scored && !previous.Scored) || (path.Scored == previous.Scored && (path.Score > previous.Score || (path.Score == previous.Score && len(path.Edges) < len(previous.Edges)))) {
			best[end] = path
		}
	}
	type unit struct {
		nodes []memory.VersionedRef
		edges []int
		path  *memory.GraphPath
		order int
	}
	units := []unit{}
	for _, item := range result.Candidates[:min(len(result.Candidates), c.AnchorCount)] {
		v := memory.VersionedRef{Ref: item.Memory.Ref, Version: item.Memory.Version}
		if eligible[v] {
			units = append(units, unit{nodes: []memory.VersionedRef{v}})
		}
	}
	chains := []unit{}
	for i, item := range result.Candidates {
		v := memory.VersionedRef{Ref: item.Memory.Ref, Version: item.Memory.Version}
		if !eligible[v] {
			continue
		}
		if path, ok := best[v]; ok {
			copy := path
			chains = append(chains, unit{nodes: copy.Nodes, edges: copy.Edges, path: &copy, order: i})
		} else {
			chains = append(chains, unit{nodes: []memory.VersionedRef{v}, order: i})
		}
	}
	sort.SliceStable(chains, func(i, j int) bool {
		a, b := chains[i].path, chains[j].path
		if a == nil || b == nil {
			return a != nil && a.Scored
		}
		if a.Scored != b.Scored {
			return a.Scored
		}
		if a.Scored && a.Score != b.Score {
			return a.Score > b.Score
		}
		return chains[i].order < chains[j].order
	})
	units = append(units, chains...)
	for _, item := range units {
		next := out.Graph.Clone()
		nodeSet := map[memory.VersionedRef]bool{}
		for _, node := range next.Nodes {
			nodeSet[memory.VersionedRef{Ref: node.Ref, Version: node.Version}] = true
		}
		for _, v := range item.nodes {
			if !nodeSet[v] {
				next.Nodes = append(next.Nodes, authoritative[v].Clone())
				nodeSet[v] = true
			}
		}
		if len(next.Nodes) > c.MaxNodes {
			stop("node_limit")
			continue
		}
		edgeSet := map[memory.Relation]int{}
		for i, edge := range next.Edges {
			edgeSet[edge] = i
		}
		indices := []int{}
		for _, index := range item.edges {
			edge := clean.Edges[index]
			mapped, ok := edgeSet[edge]
			if !ok {
				mapped = len(next.Edges)
				edgeSet[edge] = mapped
				next.Edges = append(next.Edges, edge)
			}
			indices = append(indices, mapped)
		}
		if item.path != nil {
			copy := *item.path
			copy.Nodes = append([]memory.VersionedRef(nil), item.path.Nodes...)
			copy.Edges = indices
			next.Paths = append(next.Paths, copy)
		}
		text, err := renderEvidence(next)
		if err != nil {
			return out, err
		}
		chars := utf8.RuneCountInString(text)
		if chars > c.MaxChars {
			stop("context_chars")
			continue
		}
		out.Graph = next
		out.Text = text
		out.Chars = chars
	}
	// A record may expire while other records/units are being packed. Rebuild
	// both text and graph from the final visible set, never a pre-filter cache.
	visible := out.Graph.Filter(req.Scope, func(layer string) bool { return layer == req.Layer })
	if len(visible.Nodes) != len(out.Graph.Nodes) {
		stop("records_changed")
		out.Graph = visible
		if len(visible.Nodes) == 0 {
			out.Text = ""
		} else {
			text, err := renderEvidence(visible)
			if err != nil {
				return out, err
			}
			out.Text = text
			out.Chars = utf8.RuneCountInString(text)
		}
	}
	if out.Text == "" {
		out.Text = "{}"
		out.Chars = 2
	}
	return out, ctx.Err()
}

func renderEvidence(g *memory.Subgraph) (string, error) {
	type record struct {
		ID   int    `json:"id"`
		Text string `json:"text"`
	}
	type edge struct {
		From  int    `json:"from"`
		To    int    `json:"to"`
		Type  string `json:"type"`
		Basis string `json:"basis"`
	}
	data := struct {
		Memories  []record `json:"memories"`
		Relations []edge   `json:"relations,omitempty"`
		Paths     [][]int  `json:"paths,omitempty"`
	}{}
	labels := map[memory.VersionedRef]int{}
	for i, m := range g.Nodes {
		labels[memory.VersionedRef{Ref: m.Ref, Version: m.Version}] = i + 1
		data.Memories = append(data.Memories, record{i + 1, m.Content})
	}
	for _, e := range g.Edges {
		data.Relations = append(data.Relations, edge{labels[e.From], labels[e.To], e.Type, e.Basis})
	}
	for _, p := range g.Paths {
		if len(p.Edges) > 0 {
			path := []int{}
			for _, node := range p.Nodes {
				path = append(path, labels[node])
			}
			data.Paths = append(data.Paths, path)
		}
	}
	raw, err := json.Marshal(data)
	return string(raw), err
}
