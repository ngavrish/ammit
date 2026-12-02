package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
)

func main() {
	fileSet := token.NewFileSet()
	for _, path := range os.Args[1:] {
		file, err := parser.ParseFile(fileSet, path, nil, parser.ParseComments)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		reasoned := map[int]bool{}
		for _, group := range file.Comments {
			for _, comment := range group.List {
				if strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(comment.Text, "//")), "why:") {
					lineNumber := fileSet.Position(comment.Pos()).Line
					reasoned[lineNumber], reasoned[lineNumber+1] = true, true
				}
			}
		}
		ast.Inspect(file, func(node ast.Node) bool {
			var body []ast.Stmt
			switch branch := node.(type) {
			case *ast.IfStmt:
				body = branch.Body.List
			case *ast.CaseClause:
				body = branch.Body
			default:
				return true
			}
			if len(body) != 1 {
				return true
			}
			skip, isReturn := body[0].(*ast.ReturnStmt)
			if !isReturn || len(skip.Results) != 0 {
				return true
			}
			lineNumber := fileSet.Position(skip.Pos()).Line
			if !reasoned[lineNumber] {
				fmt.Printf("%s:%d\n", path, lineNumber)
			}
			return true
		})
	}
}
