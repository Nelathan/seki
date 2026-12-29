package lang

import (
	"fmt"
	"time"
)

// Span locates a token or AST node in the cell source (1-based line/col).
type Span struct {
	Line int
	Col  int
}

func (s Span) String() string {
	return fmt.Sprintf("L%d:%d", s.Line, s.Col)
}

// Cell is a parsed sequence of statements submitted in one REPL turn.
type Cell struct {
	Stmts []Stmt
}

// Stmt is a top-level statement in a cell.
type Stmt interface {
	stmtNode()
	Pos() Span
}

type AssignStmt struct {
	Span Span
	Name string
	Expr Expr
}

func (s *AssignStmt) stmtNode() {}
func (s *AssignStmt) Pos() Span { return s.Span }

type ExprStmt struct {
	Span Span
	Expr Expr
}

func (s *ExprStmt) stmtNode() {}
func (s *ExprStmt) Pos() Span { return s.Span }

// FnStmt defines an immutable named L2 recipe (`fn name(p1, p2) { ... }`).
// Recipes are stored by source/AST in the session store (not as closures).
type FnStmt struct {
	Span   Span
	Name   string
	Params []string
	Body   []Stmt
	Source string
}

func (s *FnStmt) stmtNode() {}
func (s *FnStmt) Pos() Span { return s.Span }

// Expr is a value-producing expression.
type Expr interface {
	exprNode()
	Pos() Span
}

type IdentExpr struct {
	Span Span
	Name string
}

func (e *IdentExpr) exprNode() {}
func (e *IdentExpr) Pos() Span { return e.Span }

type StringLit struct {
	Span  Span
	Value string
}

func (e *StringLit) exprNode() {}
func (e *StringLit) Pos() Span { return e.Span }

type IntLit struct {
	Span  Span
	Value int64
}

func (e *IntLit) exprNode() {}
func (e *IntLit) Pos() Span { return e.Span }

type FloatLit struct {
	Span  Span
	Value float64
}

func (e *FloatLit) exprNode() {}
func (e *FloatLit) Pos() Span { return e.Span }

type BoolLit struct {
	Span  Span
	Value bool
}

func (e *BoolLit) exprNode() {}
func (e *BoolLit) Pos() Span { return e.Span }

type NullLit struct {
	Span Span
}

func (e *NullLit) exprNode() {}
func (e *NullLit) Pos() Span { return e.Span }

type DurationLit struct {
	Span  Span
	Text  string
	Value time.Duration
}

func (e *DurationLit) exprNode() {}
func (e *DurationLit) Pos() Span { return e.Span }

type ListLit struct {
	Span  Span
	Items []Expr
}

func (e *ListLit) exprNode() {}
func (e *ListLit) Pos() Span { return e.Span }

type RecordEntry struct {
	Key   string
	Value Expr
}

type RecordLit struct {
	Span    Span
	Entries []RecordEntry
}

func (e *RecordLit) exprNode() {}
func (e *RecordLit) Pos() Span { return e.Span }

// Arg is a positional (Name == "") or keyword (Name != "") call argument.
type Arg struct {
	Span  Span
	Name  string
	Value Expr
}

type CallExpr struct {
	Span   Span
	Callee Expr // IdentExpr or FieldExpr (method call)
	Args   []Arg
}

func (e *CallExpr) exprNode() {}
func (e *CallExpr) Pos() Span { return e.Span }

type FieldExpr struct {
	Span   Span
	Object Expr
	Field  string
}

func (e *FieldExpr) exprNode() {}
func (e *FieldExpr) Pos() Span { return e.Span }

type IndexExpr struct {
	Span   Span
	Object Expr
	Index  Expr
}

func (e *IndexExpr) exprNode() {}
func (e *IndexExpr) Pos() Span { return e.Span }

// SliceExpr represents 0-based half-open slicing: obj[start:end], obj[:end], obj[start:].
type SliceExpr struct {
	Span   Span
	Object Expr
	Start  Expr // nil means 0
	End    Expr // nil means len
}

func (e *SliceExpr) exprNode() {}
func (e *SliceExpr) Pos() Span { return e.Span }

// FallbackExpr implements Verse-style failable chaining: Left ? Right.
type FallbackExpr struct {
	Span  Span
	Left  Expr
	Right Expr
}

func (e *FallbackExpr) exprNode() {}
func (e *FallbackExpr) Pos() Span { return e.Span }

// BinaryExpr represents comparison, boolean, or arithmetic binary operations.
type BinaryExpr struct {
	Span  Span
	Op    string // &&, ||, ==, !=, <, <=, >, >=, contains, not contains, matches, not matches, +, -, *, /
	Left  Expr
	Right Expr
}

func (e *BinaryExpr) exprNode() {}
func (e *BinaryExpr) Pos() Span { return e.Span }

// UnaryExpr represents prefix unary operations (! and -).
type UnaryExpr struct {
	Span Span
	Op   string // !, -
	Expr Expr
}

func (e *UnaryExpr) exprNode() {}
func (e *UnaryExpr) Pos() Span { return e.Span }

// EffectExpr is a first-class prefix effect annotation: `@ro expr`, `@irreversible expr`.
type EffectExpr struct {
	Span   Span
	Effect string // normalized: "@readonly", "@compensable", "@irreversible"
	Expr   Expr
}

func (e *EffectExpr) exprNode() {}
func (e *EffectExpr) Pos() Span { return e.Span }

// LambdaExpr is an inline single-parameter pipeline lambda: `x => expr`.
// Lambdas are inline-only (never stored as L2 handle values).
type LambdaExpr struct {
	Span  Span
	Param string
	Body  Expr
}

func (e *LambdaExpr) exprNode() {}
func (e *LambdaExpr) Pos() Span { return e.Span }

// PipeStage is one verb in an immutable pipeline: `| verb args...`.
type PipeStage struct {
	Span Span
	Verb string
	Args []Arg
}

type PipeExpr struct {
	Span   Span
	Input  Expr
	Stages []PipeStage
}

func (e *PipeExpr) exprNode() {}
func (e *PipeExpr) Pos() Span { return e.Span }
