package graph

import (
	"errors"
)

// ErrNodeNotFound is returned when a requested table does not exist in the graph.
var ErrNodeNotFound = errors.New("table node not found in graph")

// ErrCycleDetected is returned if a circular foreign key dependency is found during sorting.
var ErrCycleDetected = errors.New("circular dependency detected in schema graph")

// TableNode represents a single table in the database schema.
type TableNode struct {
	TableName string
	RawDDL    string
	Intent    string    // Generated natural language summary of the table
	Embedding []float32 // Vector embedding of the Intent for SQLite-VSS

	// References holds pointers to tables that THIS table depends on.
	// E.g., If 'orders' has a foreign key to 'customers', 'customers' is in this slice.
	// This represents outbound edges in our DAG.
	References []*TableNode

	// ReferencedBy holds pointers to tables that depend on THIS table.
	// E.g., 'customers' would have 'orders' in this slice.
	// This represents inbound edges and is useful for cycle detection/traversal.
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

// GraphManager defines the operations available on the SchemaGraph.
// Using an interface here ensures we can easily mock the graph for testing the LLM orchestrator.
type GraphManager interface {
	// AddNode creates a new table node in the graph if it doesn't already exist.
	AddNode(tableName string, rawDDL string) error

	// AddEdge creates a directed edge representing a foreign key constraint.
	// 'fromTable' is the table holding the foreign key.
	// 'toTable' is the table being referenced.
	AddEdge(fromTable string, toTable string) error

	// GetNode retrieves a specific node by its table name.
	GetNode(tableName string) (*TableNode, error)

	// TopologicalSort returns a slice of nodes ordered bottom-up.
	// Tables with NO foreign keys come first, followed by tables that depend on them.
	// The implementation must handle or gracefully break circular dependencies.
	TopologicalSort() ([]*TableNode, error)
}

// AddNode stub
func (g *SchemaGraph) AddNode(tableName string, rawDDL string) error {
	return nil
}

// AddEdge stub
func (g *SchemaGraph) AddEdge(fromTable string, toTable string) error {
	return nil
}

// GetNode stub
func (g *SchemaGraph) GetNode(tableName string) (*TableNode, error) {
	node, ok := g.Nodes[tableName]
	if !ok {
		return nil, ErrNodeNotFound
	}
	return node, nil
}

// TopologicalSort stub
func (g *SchemaGraph) TopologicalSort() ([]*TableNode, error) {
	// Return a stubbed ordered list
	return []*TableNode{
		{TableName: "users"},
	}, nil
}