package memory_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/read"
)

type graphRecallStub struct{ result memory.RecallResult }

func (s graphRecallStub) Retrieve(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
	return nil, errors.New("rich capability was bypassed")
}
func (s graphRecallStub) RetrieveGraph(context.Context, memory.RetrieveRequest) (memory.RecallResult, error) {
	return s.result, nil
}

func subgraphRecords(t *testing.T) []memory.Memory {
	t.Helper()
	e := newEngine(t, testConfig(t))
	out := []memory.Memory{}
	for _, text := range []string{"original design", "build decision", "deployment observation"} {
		result, err := e.Remember(context.Background(), memory.RememberRequest{Scope: testScope(), Content: text})
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, result.Memories[0])
	}
	return out
}
func nodeVersion(m memory.Memory) memory.VersionedRef {
	return memory.VersionedRef{Ref: m.Ref, Version: m.Version}
}
func recallGraph(a, b memory.Memory) memory.RecallResult {
	edge := memory.Relation{From: nodeVersion(a), To: nodeVersion(b), Type: "host/association", Basis: "host declared source", Strength: 1}
	graph := &memory.Subgraph{Nodes: []memory.Memory{a, b}, Edges: []memory.Relation{edge}, Paths: []memory.GraphPath{{Query: "q", Nodes: []memory.VersionedRef{nodeVersion(a), nodeVersion(b)}, Edges: []int{0}}}, Traversals: []memory.GraphTraversal{{Query: "q", Partition: a.Ref.Partition, Seeds: []memory.VersionedRef{nodeVersion(a)}}}}
	return memory.RecallResult{Candidates: []memory.Candidate{{Memory: b}}, Subgraph: graph}
}

func TestRecallPropagatesAndMergesSubgraphsAcrossPlans(t *testing.T) {
	records := subgraphRecords(t)
	a, b, c := records[0], records[1], records[2]
	first, second := recallGraph(a, b), recallGraph(b, c)
	for _, mode := range []string{"sequence", "parallel", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			secondary := memory.ReadPlanFunc(func(context.Context, memory.Registry, memory.Query) (memory.RecallResult, error) { return second, nil })
			var plan memory.ReadPlan
			switch mode {
			case "sequence":
				plan = read.Sequence(read.Required("first", read.From("facts")), read.Required("second", secondary))
			case "parallel":
				plan = read.Parallel(2, read.Required("first", read.From("facts")), read.Required("second", secondary))
			case "fallback":
				plan = read.Fallback(read.From("facts"), secondary, 2)
			}
			e := newEngine(t, memory.Config{Layers: []memory.LayerSpec{{Name: "facts", Retriever: graphRecallStub{first}}}, ReadPlan: plan})
			result, err := e.Recall(context.Background(), memory.Query{Scope: testScope(), Text: "q", Limit: 2})
			if err != nil || len(result.Candidates) != 2 || result.Subgraph == nil {
				t.Fatalf("graph lost by %s: %+v %v", mode, result, err)
			}
			graph := result.Subgraph
			if len(graph.Nodes) != 3 || len(graph.Edges) != 2 || len(graph.Paths) != 2 {
				t.Fatalf("bad graph union: %+v", graph)
			}
			for _, path := range graph.Paths {
				if len(path.Edges) != 1 {
					t.Fatal("path shape changed")
				}
				edge := graph.Edges[path.Edges[0]]
				if edge.From != path.Nodes[0] || edge.To != path.Nodes[1] {
					t.Fatal("merged edge indexes were not remapped")
				}
			}
			graph.Paths[0].Edges[0] = 99
			graph.Nodes[0].Content = "mutated"
			if first.Subgraph.Paths[0].Edges[0] != 0 || first.Subgraph.Nodes[0].Content == "mutated" {
				t.Fatal("plan result aliases plugin graph")
			}
			if mode != "fallback" {
				limited, err := e.Recall(context.Background(), memory.Query{Scope: testScope(), Text: "q", Limit: 1})
				if err != nil || len(limited.Subgraph.Nodes) != 2 || len(limited.Subgraph.Edges) != 1 || len(limited.Subgraph.Paths) != 1 {
					t.Fatalf("final cap left unrelated paths: %+v %v", limited, err)
				}
			}
		})
	}
}

func TestRecallFiltersForeignAndInvisibleGraphNodesAndRoutes(t *testing.T) {
	records := subgraphRecords(t)
	a, bridge, c := records[0], records[1], records[2]
	for _, mode := range []string{"tenant", "namespace", "owner-type", "owner-id", "layer", "expired", "deleted", "zero-version"} {
		t.Run(mode, func(t *testing.T) {
			bad := bridge.Clone()
			bad.Content = "FOREIGN_SECRET"
			switch mode {
			case "tenant":
				bad.Ref.Partition.Scope.Tenant = "other"
			case "namespace":
				bad.Ref.Partition.Scope.Namespace = "other"
			case "owner-type":
				bad.Ref.Partition.Scope.OwnerType = "project"
			case "owner-id":
				bad.Ref.Partition.Scope.OwnerID = "bob"
			case "layer":
				bad.Ref.Partition.Layer = "unknown"
			case "expired":
				past := time.Now().Add(-time.Hour)
				bad.ExpiresAt = &past
			case "deleted":
				bad.Status = memory.StatusDeleted
			case "zero-version":
				bad.Version = 0
			}
			left, right := recallGraph(a, bad), recallGraph(bad, c)
			graph := memory.MergeSubgraphs(left.Subgraph, right.Subgraph)
			graph.Paths = []memory.GraphPath{{Query: "q", Nodes: []memory.VersionedRef{nodeVersion(a), nodeVersion(bad), nodeVersion(c)}, Edges: []int{0, 1}}}
			result := memory.RecallResult{Candidates: []memory.Candidate{{Memory: c}}, Subgraph: graph}
			e := newEngine(t, memory.Config{Layers: []memory.LayerSpec{{Name: "facts", Retriever: graphRecallStub{result}}}, ReadPlan: read.From("facts")})
			got, err := e.Recall(context.Background(), memory.Query{Scope: testScope(), Text: "q", Limit: 1})
			if err != nil || got.Subgraph == nil || len(got.Candidates) != 1 || len(got.Subgraph.Nodes) != 2 || len(got.Subgraph.Edges) != 0 || len(got.Subgraph.Paths) != 0 || !got.Subgraph.Truncated {
				t.Fatalf("graph boundary leak: %+v %v", got, err)
			}
			encoded, err := json.Marshal(got)
			if err != nil || strings.Contains(string(encoded), "FOREIGN_SECRET") {
				t.Fatal("foreign body leaked", err)
			}
		})
	}
}
