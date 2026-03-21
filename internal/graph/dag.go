package graph

import (
	"errors"
	"github.com/SrabanMondal/text2sql/internal/db"
)

// ErrNodeNotFound is returned when a requested table does not exist in the graph.
var ErrNodeNotFound = errors.New("table node not found in graph")

// TableNode represents a single table in the database schema.
type TableNode struct {
	TableName        string
	Columns          []db.ColumnData
	Intent           string // Generated natural language summary
	IntentSource     string
	IntentConfidence float64
	Embedding        []float32 // Vector embedding

	References   []*TableNode
	ReferencedBy []*TableNode
}

// SchemaGraph implements the GraphManager interface and holds the state of the graph.
type SchemaGraph struct {
	Nodes map[string]*TableNode
}

// NewSchemaGraph initializes a empty graph.
func NewSchemaGraph() *SchemaGraph {
	return &SchemaGraph{
		Nodes: make(map[string]*TableNode),
	}
}

// Manager defines the operations available on the SchemaGraph.
type Manager interface {
	AddNode(tableName string, columns []db.ColumnData) error
	AddEdge(fromTable string, toTable string) error
	GetNode(tableName string) (*TableNode, error)
	GetNodes() []*TableNode
	TopologicalSort() ([]*TableNode, error)
}

// AddNode creates a new table node.
func (g *SchemaGraph) AddNode(tableName string, columns []db.ColumnData) error {
	if _, exists := g.Nodes[tableName]; !exists {
		g.Nodes[tableName] = &TableNode{
			TableName: tableName,
			Columns:   columns,
		}
	}
	return nil
}

// AddEdge creates a directed edge representing a foreign key constraint.
func (g *SchemaGraph) AddEdge(fromTable string, toTable string) error {
	fromNode, ok := g.Nodes[fromTable]
	if !ok {
		return ErrNodeNotFound
	}
	toNode, ok := g.Nodes[toTable]
	if !ok {
		return ErrNodeNotFound
	}

	fromNode.References = append(fromNode.References, toNode)
	toNode.ReferencedBy = append(toNode.ReferencedBy, fromNode)
	return nil
}

// GetNode retrieves a specific node by its table name.
func (g *SchemaGraph) GetNode(tableName string) (*TableNode, error) {
	node, ok := g.Nodes[tableName]
	if !ok {
		return nil, ErrNodeNotFound
	}
	return node, nil
}

// GetNodes returns all nodes.
func (g *SchemaGraph) GetNodes() []*TableNode {
	nodes := make([]*TableNode, 0, len(g.Nodes))
	for _, n := range g.Nodes {
		nodes = append(nodes, n)
	}
	return nodes
}

func (g *SchemaGraph) TopologicalSort() ([]*TableNode, error) {
	visited := make(map[string]bool)
	tempMarks := make(map[string]bool)
	var sorted []*TableNode
	var visit func(n *TableNode)
	visit = func(n *TableNode) {
		if tempMarks[n.TableName] {
			return // cycle detected, ignore and continue best-effort
		}
		if !visited[n.TableName] {
			tempMarks[n.TableName] = true
			for _, ref := range n.References {
				visit(ref)
			}
			visited[n.TableName] = true
			tempMarks[n.TableName] = false
			sorted = append([]*TableNode{n}, sorted...)
		}
	}
	for _, node := range g.Nodes {
		if !visited[node.TableName] {
			visit(node)
		}
	}
	return sorted, nil
}
