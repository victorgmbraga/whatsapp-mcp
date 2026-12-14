package wa

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// writeCalls are the whatsmeow calls that put something into WhatsApp under
// the user's name: a message, an upload for one, an edit, a revoke, a
// reaction, a read receipt or a typing indicator.
var writeCalls = regexp.MustCompile(`\.(SendMessage|SendFBMessage|Upload\w*|SendChatPresence|SendPresence|MarkRead|RevokeMessage|BuildRevoke|BuildEdit|BuildReaction|BuildPollCreation|BuildPollVote|SetStatusMessage|SetGroup\w*|CreateGroup|LeaveGroup|JoinGroup\w*|UpdateGroupParticipants)\(`)

// This server reads. Sending was removed rather than switched off, and this
// keeps it removed: a write call anywhere in the source fails the build's
// tests, whatever flag or tool it hides behind.
func TestNoCodePathWritesToWhatsApp(t *testing.T) {
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "dist":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(src), "\n") {
			if m := writeCalls.FindString(line); m != "" {
				t.Errorf("%s:%d calls %s, which writes to WhatsApp. This server is read-only", path, i+1, strings.TrimSuffix(m, "("))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
}

var allowedWhatsmeowSymbols = map[string]bool{
	"Client":                        true,
	"NewClient":                     true,
	"GetLatestVersion":              true,
	"GetMediaType":                  true,
	"AddEventHandler":               true,
	"Connect":                       true,
	"Disconnect":                    true,
	"GetQRChannel":                  true,
	"Download":                      true,
	"DownloadToFile":                true,
	"DecryptPollVote":               true,
	"DecryptReaction":               true,
	"GetGroupInfo":                  true,
	"GetJoinedGroups":               true,
	"GetProfilePictureInfo":         true,
	"Store":                         true,
	"ErrProfilePictureNotSet":       true,
	"ErrProfilePictureUnauthorized": true,
	"MediaImage":                    true,
	"MediaVideo":                    true,
	"MediaAudio":                    true,
	"MediaDocument":                 true,
	"QRChannelItem":                 true,
	"QRChannelSuccess":              true,
	"MediaType":                     true,
}

func isWMExpr(expr ast.Expr, wmVars, nonWMVars map[string]bool) bool {
	switch x := expr.(type) {
	case *ast.Ident:
		if wmVars[x.Name] {
			return true
		}
		return x.Name == "wm" && !nonWMVars[x.Name]
	case *ast.SelectorExpr:
		return x.Sel.Name == "wm"
	case *ast.ParenExpr:
		return isWMExpr(x.X, wmVars, nonWMVars)
	}
	return false
}

func isWebMessageType(expr ast.Expr) bool {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == "waWeb" && sel.Sel.Name == "WebMessageInfo"
}

func isWhatsmeowClientType(expr ast.Expr, wmPkgs map[string]bool) bool {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && wmPkgs[id.Name] && sel.Sel.Name == "Client"
}

func isWhatsmeowClientExpr(expr ast.Expr, wmPkgs, wmVars, nonWMVars map[string]bool) bool {
	if isWMExpr(expr, wmVars, nonWMVars) {
		return true
	}
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && wmPkgs[id.Name] && sel.Sel.Name == "NewClient"
}

func TestWhatsmeowCallsAreStrictlyReadOnly(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "dist":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}

		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Errorf("parse %s: %v", path, err)
			return nil
		}

		wmPkgs := map[string]bool{}
		for _, imp := range f.Imports {
			impPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			if impPath != "go.mau.fi/whatsmeow" && !strings.HasPrefix(impPath, "go.mau.fi/whatsmeow/") {
				continue
			}
			if imp.Name != nil && imp.Name.Name == "." {
				pos := fset.Position(imp.Pos())
				t.Errorf("%s:%d dot-imports %q, hiding read-only checks", pos.Filename, pos.Line, impPath)
				continue
			}
			if impPath == "go.mau.fi/whatsmeow" {
				name := "whatsmeow"
				if imp.Name != nil {
					if imp.Name.Name == "_" {
						continue
					}
					name = imp.Name.Name
				}
				wmPkgs[name] = true
			}
		}

		inspectNode := func(rootNode ast.Node, wmVars, nonWMVars map[string]bool) {
			ast.Inspect(rootNode, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.Ident:
					if node.Name == "DangerousInternals" {
						pos := fset.Position(node.Pos())
						t.Errorf("%s:%d references DangerousInternals", pos.Filename, pos.Line)
					}
				case *ast.SelectorExpr:
					isPackageSel := false
					if id, ok := node.X.(*ast.Ident); ok && wmPkgs[id.Name] {
						isPackageSel = true
					}
					if isPackageSel || isWMExpr(node.X, wmVars, nonWMVars) {
						if !allowedWhatsmeowSymbols[node.Sel.Name] {
							pos := fset.Position(node.Pos())
							t.Errorf("%s:%d uses non-allowlisted whatsmeow symbol %q", pos.Filename, pos.Line, node.Sel.Name)
						}
					}
				}
				return true
			})
		}

		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok {
				inspectNode(decl, nil, nil)
				continue
			}
			wmVars := map[string]bool{}
			nonWMVars := map[string]bool{}
			if fd.Type != nil && fd.Type.Params != nil {
				for _, field := range fd.Type.Params.List {
					if isWebMessageType(field.Type) {
						for _, name := range field.Names {
							nonWMVars[name.Name] = true
						}
					} else if isWhatsmeowClientType(field.Type, wmPkgs) {
						for _, name := range field.Names {
							wmVars[name.Name] = true
						}
					}
				}
			}
			if fd.Body != nil {
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					switch stmt := n.(type) {
					case *ast.AssignStmt:
						for i, lhs := range stmt.Lhs {
							id, ok := lhs.(*ast.Ident)
							if !ok || i >= len(stmt.Rhs) {
								continue
							}
							if isWhatsmeowClientExpr(stmt.Rhs[i], wmPkgs, wmVars, nonWMVars) {
								wmVars[id.Name] = true
								delete(nonWMVars, id.Name)
							} else if id.Name == "wm" {
								if call, ok := stmt.Rhs[i].(*ast.CallExpr); ok {
									if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "GetMessage" {
										nonWMVars[id.Name] = true
									}
								}
							}
						}
					case *ast.ValueSpec:
						if isWebMessageType(stmt.Type) {
							for _, name := range stmt.Names {
								nonWMVars[name.Name] = true
							}
						} else if isWhatsmeowClientType(stmt.Type, wmPkgs) {
							for _, name := range stmt.Names {
								wmVars[name.Name] = true
							}
						}
					}
					return true
				})
			}
			inspectNode(fd, wmVars, nonWMVars)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
}
