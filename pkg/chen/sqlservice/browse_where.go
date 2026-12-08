package sqlservice

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jumpserver/koko/pkg/chen/dialect"
	pg "github.com/pganalyze/pg_query_go/v6"
	"github.com/pingcap/tidb/pkg/parser"
	"github.com/pingcap/tidb/pkg/parser/ast"
	"github.com/pingcap/tidb/pkg/parser/format"
	"github.com/pingcap/tidb/pkg/parser/mysql"
	"github.com/pingcap/tidb/pkg/parser/opcode"
	"google.golang.org/protobuf/proto"
)

// ValidateBrowseWhere proves a bounded expression grammar, not just a SELECT
// classification. Functions, subqueries, parameters and statement tails cannot
// enter this path. Server semantic/type checks still run on the same connection.
func ValidateBrowseWhere(d dialect.ID, where string, opts AnalyzeOptions, columns []EditColumn) error {
	return validateBrowseWhere(d, where, opts, columns, false)
}

func ValidateBrowseWhereForReexecution(d dialect.ID, where string, opts AnalyzeOptions, columns []EditColumn) error {
	return validateBrowseWhere(d, where, opts, columns, true)
}

// BrowseWhereReplay describes an already validated filter. Only schema column
// names and predicate operators may be copied into the recording.
func BrowseWhereReplay(d dialect.ID, where string, opts AnalyzeOptions, columns []EditColumn) string {
	if len(where) > 16384 {
		return ""
	}
	mode, err := mysql.GetSQLMode(opts.MySQLSQLMode)
	if err != nil {
		return ""
	}
	known := make(map[string]string, len(columns))
	for _, column := range columns {
		known[editNameKey(column.Name, d)] = column.Name
	}
	var out strings.Builder
	end, lastHidden := 0, false
	tokens := lexMode(where, d, mode.HasANSIQuotesMode(), mode.HasNoBackslashEscapesMode())
	for i, t := range tokens {
		if t.kind == 'c' {
			if strings.HasPrefix(t.text, "/*") && (!t.closed || strings.HasPrefix(t.text, "/*!") || strings.HasPrefix(strings.ToUpper(t.text), "/*M!")) {
				return ""
			}
			continue
		}
		if (t.quoted || t.kind == 's') && !t.closed {
			return ""
		}
		piece := "?"
		// Quoted literal prefixes (e.g. N'…') and numeric suffixes (e.g.
		// 1e2) can look like column names when the editor lexer splits them.
		literalPart := !t.quoted && t.ident() && lastHidden && t.start == end && browseExponent.MatchString(t.text)
		if !t.quoted && i+1 < len(tokens) && tokens[i+1].kind == 's' && t.end == tokens[i+1].start {
			switch strings.ToUpper(t.text) {
			case "E", "N", "B", "X":
				literalPart = true
			}
		}
		if t.kind != 's' && !literalPart {
			switch strings.ToUpper(t.text) {
			case "AND", "OR", "NOT", "IS", "NULL", "LIKE", "ILIKE", "IN", "BETWEEN", "=", "<", ">", "!", "(", ")", ",":
				piece = strings.ToUpper(t.text)
			case "TRUE", "FALSE":
			default:
				if t.ident() {
					name, ok := known[editNameKey(t.name(d), d)]
					if !ok {
						return ""
					}
					piece = quoteIdentifier(name, d, t.quote)
				} else if !(t.kind >= '0' && t.kind <= '9' || t.kind == '.' || t.kind == '+' || t.kind == '-') {
					return ""
				}
			}
		}
		if out.Len() != 0 && t.start > end {
			out.WriteByte(' ')
		}
		if piece != "?" || !lastHidden || t.start != end {
			out.WriteString(piece)
		}
		end, lastHidden = t.end, piece == "?"
	}
	return out.String()
}

func validateBrowseWhere(d dialect.ID, where string, opts AnalyzeOptions, columns []EditColumn, reexecute bool) error {
	if strings.TrimSpace(where) == "" {
		return nil
	}
	bad := errors.New("WHERE supports column comparisons, AND/OR/NOT, NULL, LIKE, IN and BETWEEN; functions, subqueries and statement clauses are unavailable")
	if len(where) > 16384 || strings.ContainsRune(where, 0) {
		return bad
	}
	known := func(name string) bool {
		for _, c := range columns {
			if editNameKey(name, d) == editNameKey(c.Name, d) {
				return true
			}
		}
		return false
	}
	document := "SELECT 1 WHERE (\n" + where + "\n)"
	if d == dialect.PostgreSQL {
		tree, err := pg.Parse(document)
		if err != nil {
			return err
		}
		if len(tree.Stmts) != 1 {
			return bad
		}
		stmt := tree.Stmts[0].Stmt.GetSelectStmt()
		if stmt == nil || stmt.WhereClause == nil {
			return bad
		}
		expr := stmt.WhereClause
		stmt.WhereClause = nil
		base, _ := pg.Parse("SELECT 1")
		if !proto.Equal(stmt, base.Stmts[0].Stmt.GetSelectStmt()) {
			return bad
		}
		if reexecute {
			_, err := AnalyzeQueryPageForReexecution(d, document, opts)
			return err
		}
		var visit func(*pg.Node, int) bool
		visit = func(n *pg.Node, depth int) bool {
			if n == nil || depth > 32 {
				return false
			}
			all := func(ns []*pg.Node) bool {
				if len(ns) > 100 {
					return false
				}
				for _, n := range ns {
					if !visit(n, depth+1) {
						return false
					}
				}
				return true
			}
			switch {
			case n.GetColumnRef() != nil:
				fields := n.GetColumnRef().Fields
				return len(fields) == 1 && fields[0].GetString_() != nil && known(fields[0].GetString_().Sval)
			case n.GetAConst() != nil:
				return n.GetAConst().GetBsval() == nil
			case n.GetBoolExpr() != nil:
				return all(n.GetBoolExpr().Args)
			case n.GetNullTest() != nil:
				return visit(n.GetNullTest().Arg, depth+1)
			case n.GetBooleanTest() != nil:
				return visit(n.GetBooleanTest().Arg, depth+1)
			case n.GetList() != nil:
				return all(n.GetList().Items)
			case n.GetAExpr() != nil:
				a := n.GetAExpr()
				switch a.Kind {
				case pg.A_Expr_Kind_AEXPR_OP, pg.A_Expr_Kind_AEXPR_IN, pg.A_Expr_Kind_AEXPR_LIKE, pg.A_Expr_Kind_AEXPR_ILIKE, pg.A_Expr_Kind_AEXPR_BETWEEN, pg.A_Expr_Kind_AEXPR_NOT_BETWEEN:
				default:
					return false
				}
				if len(a.Name) != 1 || a.Name[0].GetString_() == nil {
					return false
				}
				switch a.Name[0].GetString_().Sval {
				case "=", "<>", "!=", "<", ">", "<=", ">=", "~~", "!~~", "~~*", "!~~*", "BETWEEN", "NOT BETWEEN":
				default:
					return false
				}
				return visit(a.Lexpr, depth+1) && visit(a.Rexpr, depth+1)
			}
			return false
		}
		if !visit(expr, 0) {
			return bad
		}
		return nil
	}
	if !d.UsesMySQLSyntax() {
		switch d {
		case dialect.Oracle, dialect.SQLServer, dialect.DB2, dialect.Dameng, dialect.OceanBaseOracle, dialect.ClickHouse:
			if reexecute {
				// The portable query parser must see exactly the enclosing WHERE.
				// A balanced inner expression cannot close it to add UNION/FROM.
				depth := 0
				for _, token := range lex(where, d) {
					if token.quoted || token.kind == 's' || token.kind == 'c' {
						continue
					}
					switch token.text {
					case "(":
						depth++
					case ")":
						depth--
						if depth < 0 {
							return bad
						}
					}
				}
				if depth != 0 {
					return bad
				}
				_, err := AnalyzeQueryPageForReexecution(d, document, opts)
				return err
			}
			if validatePortableBrowseWhere(d, where, known) {
				return nil
			}
			return bad
		default:
			return ErrUnsupportedDialect
		}
	}
	if err := ValidateBrowseSQLMode(d, opts); err != nil {
		return err
	}
	if d == dialect.MariaDB || d == dialect.OceanBaseMySQL {
		mode, _ := mysql.GetSQLMode(opts.MySQLSQLMode)
		// Vendor executable comments have different activation rules. Inspect
		// lexer comment tokens, never quoted strings; the AST remains mandatory.
		for _, token := range lexMode(document, d, mode.HasANSIQuotesMode(), mode.HasNoBackslashEscapesMode()) {
			if token.kind == 'c' && (strings.HasPrefix(token.text, "/*!") || strings.HasPrefix(strings.ToUpper(token.text), "/*M!")) {
				return errors.New("Executable comments are unavailable in handwritten browse conditions")
			}
		}
	}
	input, err := mysqlParserInput(document, opts)
	if err != nil {
		return err
	}
	p := parser.New()
	mode, err := mysql.GetSQLMode(opts.MySQLSQLMode)
	if err != nil {
		return err
	}
	p.SetSQLMode(mode)
	nodes, _, err := p.ParseSQL(input)
	if err != nil {
		return err
	}
	if len(nodes) != 1 {
		return bad
	}
	stmt, ok := nodes[0].(*ast.SelectStmt)
	if !ok || stmt.Where == nil {
		return bad
	}
	expr := stmt.Where
	stmt.Where = nil
	var restored strings.Builder
	if stmt.Restore(format.NewRestoreCtx(format.DefaultRestoreFlags, &restored)) != nil || restored.String() != "SELECT 1" {
		return bad
	}
	if reexecute {
		_, err := AnalyzeQueryPageForReexecution(d, document, opts)
		return err
	}
	v := &browseWhereVisitor{known: known}
	_, ok = expr.Accept(v)
	if !ok || v.invalid {
		return bad
	}
	return nil
}

type browseWhereVisitor struct {
	known   func(string) bool
	invalid bool
	depth   int
}

func (v *browseWhereVisitor) Enter(n ast.Node) (ast.Node, bool) {
	v.depth++
	if v.depth > 32 {
		v.invalid = true
	}
	switch e := n.(type) {
	case *ast.ColumnNameExpr:
		if e.Name.Schema.O != "" || e.Name.Table.O != "" || !v.known(e.Name.Name.O) {
			v.invalid = true
		}
		return n, true
	case ast.ParamMarkerExpr:
		v.invalid = true
		return n, true
	case ast.ValueExpr:
		return n, true
	case *ast.ParenthesesExpr, *ast.IsNullExpr, *ast.IsTruthExpr, *ast.BetweenExpr, *ast.PatternLikeOrIlikeExpr:
	case *ast.PatternInExpr:
		if e.Sel != nil || len(e.List) > 100 {
			v.invalid = true
		}
	case *ast.BinaryOperationExpr:
		switch e.Op {
		case opcode.LogicAnd, opcode.LogicOr, opcode.EQ, opcode.NE, opcode.LT, opcode.LE, opcode.GT, opcode.GE, opcode.NullEQ:
		default:
			v.invalid = true
		}
	case *ast.UnaryOperationExpr:
		switch e.Op {
		case opcode.Not, opcode.Not2:
		case opcode.Plus, opcode.Minus:
			if _, ok := e.V.(ast.ValueExpr); !ok {
				v.invalid = true
			}
		default:
			v.invalid = true
		}
	default:
		v.invalid = true
	}
	return n, v.invalid
}
func (v *browseWhereVisitor) Leave(n ast.Node) (ast.Node, bool) { v.depth--; return n, !v.invalid }

// ValidateBrowseSQLMode admits only modes whose predicate/parameter semantics
// are represented by the bounded MySQL AST path. Ordinary SQL is unaffected.
func ValidateBrowseSQLMode(d dialect.ID, opts AnalyzeOptions) error {
	if d != dialect.MariaDB && d != dialect.OceanBaseMySQL {
		return nil
	}
	for _, mode := range strings.Split(opts.MySQLSQLMode, ",") {
		switch mode {
		case "ORACLE", "MSSQL", "DB2", "MAXDB", "POSTGRESQL", "MYSQL323", "MYSQL40", "EMPTY_STRING_IS_NULL":
			return fmt.Errorf("Database browsing does not support SQL mode %s on %s", mode, d)
		}
	}
	if _, err := mysql.GetSQLMode(opts.MySQLSQLMode); err != nil {
		return fmt.Errorf("Database browsing cannot verify this %s SQL mode: %w", d, err)
	}
	return nil
}
