package wa

import (
	"fmt"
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
// reaction, a read receipt, a typing indicator, or an account/group mutation.
var writeCalls = regexp.MustCompile(`\.(SendMessage|SendFBMessage|SendPeerMessage|SendNewsletterMessage|SendAppState|SendMediaRetryReceipt|SendUnavailableReceipt|SendChatPresence|SendPresence|SendNode|SendIQ|Upload\w*|MarkRead|RevokeMessage|BuildRevoke|BuildEdit|BuildReaction|BuildPollCreation|BuildPollVote|BuildMessage|SetStatusMessage|SetGroup\w*|SetDisappearingTimer|SetDefaultDisappearingTimer|SetPrivacySetting|SetForceActiveDeliveryReceipts|SetPassive|CreateGroup|LeaveGroup|JoinGroup\w*|UpdateGroupParticipants|UpdateBlocklist|SubscribePresence|FollowNewsletter|UnfollowNewsletter|NewsletterMarkViewed|NewsletterSendReaction|CreateNewsletter|Logout)\(`)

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
	"ErrMediaDownloadFailedWith403": true,
	"ErrMediaDownloadFailedWith404": true,
	"ErrMediaDownloadFailedWith410": true,
	"ErrNotConnected":               true,
	"MediaImage":                    true,
	"MediaVideo":                    true,
	"MediaAudio":                    true,
	"MediaDocument":                 true,
	"QRChannelItem":                 true,
	"QRChannelSuccess":              true,
	"MediaType":                     true,
}

type parsedFile struct {
	path   string
	file   *ast.File
	wmPkgs map[string]bool
}

type pkgClientIndex struct {
	wmFields  map[string]bool
	wmFuncs   map[string]bool
	wmGlobals map[string]bool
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

func isWhatsmeowClientExpr(expr ast.Expr, wmPkgs, wmVars, nonWMVars map[string]bool, idx pkgClientIndex) bool {
	switch x := expr.(type) {
	case *ast.Ident:
		if wmVars[x.Name] || (idx.wmGlobals[x.Name] && !nonWMVars[x.Name]) {
			return true
		}
		return x.Name == "wm" && !nonWMVars[x.Name]
	case *ast.SelectorExpr:
		return idx.wmFields[x.Sel.Name] || x.Sel.Name == "wm"
	case *ast.ParenExpr:
		return isWhatsmeowClientExpr(x.X, wmPkgs, wmVars, nonWMVars, idx)
	case *ast.StarExpr:
		return isWhatsmeowClientExpr(x.X, wmPkgs, wmVars, nonWMVars, idx)
	case *ast.TypeAssertExpr:
		return isWhatsmeowClientType(x.Type, wmPkgs)
	case *ast.CallExpr:
		switch fn := x.Fun.(type) {
		case *ast.Ident:
			return idx.wmFuncs[fn.Name]
		case *ast.SelectorExpr:
			if id, ok := fn.X.(*ast.Ident); ok && wmPkgs[id.Name] && fn.Sel.Name == "NewClient" {
				return true
			}
			return idx.wmFuncs[fn.Sel.Name]
		}
	}
	return false
}

func checkReadOnlyFiles(fset *token.FileSet, files []parsedFile) []string {
	var violations []string
	addErr := func(pos token.Pos, format string, args ...any) {
		p := fset.Position(pos)
		violations = append(violations, fmt.Sprintf("%s:%d %s", p.Filename, p.Line, fmt.Sprintf(format, args...)))
	}

	idx := pkgClientIndex{
		wmFields:  map[string]bool{},
		wmFuncs:   map[string]bool{},
		wmGlobals: map[string]bool{},
	}

	// Pass 1: inspect imports, collect struct fields, package vars, and
	// functions/methods that hold or return a whatsmeow.Client, and forbid
	// embedding whatsmeow.Client (which would promote write methods).
	for i := range files {
		pf := &files[i]
		pf.wmPkgs = map[string]bool{}
		for _, imp := range pf.file.Imports {
			impPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			if impPath != "go.mau.fi/whatsmeow" && !strings.HasPrefix(impPath, "go.mau.fi/whatsmeow/") {
				continue
			}
			if impPath == "go.mau.fi/whatsmeow/appstate" {
				addErr(imp.Pos(), "imports %q, which constructs WhatsApp account mutations", impPath)
				continue
			}
			if imp.Name != nil && imp.Name.Name == "." {
				addErr(imp.Pos(), "dot-imports %q, hiding read-only checks", impPath)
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
				pf.wmPkgs[name] = true
			}
		}

		for _, decl := range pf.file.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch sp := spec.(type) {
					case *ast.TypeSpec:
						ast.Inspect(sp.Type, func(n ast.Node) bool {
							st, ok := n.(*ast.StructType)
							if !ok || st.Fields == nil {
								return true
							}
							for _, field := range st.Fields.List {
								if !isWhatsmeowClientType(field.Type, pf.wmPkgs) {
									continue
								}
								if len(field.Names) == 0 {
									addErr(field.Pos(), "embeds whatsmeow.Client, promoting write methods")
									continue
								}
								for _, name := range field.Names {
									idx.wmFields[name.Name] = true
								}
							}
							return true
						})
					case *ast.ValueSpec:
						if isWhatsmeowClientType(sp.Type, pf.wmPkgs) {
							for _, name := range sp.Names {
								idx.wmGlobals[name.Name] = true
							}
						}
						for j, val := range sp.Values {
							if j < len(sp.Names) && isWhatsmeowClientExpr(val, pf.wmPkgs, nil, nil, idx) {
								idx.wmGlobals[sp.Names[j].Name] = true
							}
						}
					}
				}
			case *ast.FuncDecl:
				if d.Type != nil && d.Type.Results != nil {
					for _, res := range d.Type.Results.List {
						if isWhatsmeowClientType(res.Type, pf.wmPkgs) {
							idx.wmFuncs[d.Name.Name] = true
						}
					}
				}
			}
		}
	}

	// Pass 2: verify every selector on the whatsmeow package or on any
	// whatsmeow.Client expression is strictly allowlisted.
	for _, pf := range files {
		inspectNode := func(rootNode ast.Node, wmVars, nonWMVars map[string]bool) {
			ast.Inspect(rootNode, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.Ident:
					if node.Name == "DangerousInternals" {
						addErr(node.Pos(), "references DangerousInternals")
					}
				case *ast.SelectorExpr:
					isPackageSel := false
					if id, ok := node.X.(*ast.Ident); ok && pf.wmPkgs[id.Name] {
						isPackageSel = true
					}
					if isPackageSel || isWhatsmeowClientExpr(node.X, pf.wmPkgs, wmVars, nonWMVars, idx) {
						if !allowedWhatsmeowSymbols[node.Sel.Name] {
							addErr(node.Pos(), "uses non-allowlisted whatsmeow symbol %q", node.Sel.Name)
						}
					}
				}
				return true
			})
		}

		for _, decl := range pf.file.Decls {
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
					} else if isWhatsmeowClientType(field.Type, pf.wmPkgs) {
						for _, name := range field.Names {
							wmVars[name.Name] = true
						}
					}
				}
			}
			if fd.Body != nil {
				// Propagate local aliases to a fixed point (e.g. a := c.raw; b := a).
				for changed := true; changed; {
					changed = false
					ast.Inspect(fd.Body, func(n ast.Node) bool {
						switch stmt := n.(type) {
						case *ast.AssignStmt:
							for i, lhs := range stmt.Lhs {
								id, ok := lhs.(*ast.Ident)
								if !ok || i >= len(stmt.Rhs) {
									continue
								}
								if isWhatsmeowClientExpr(stmt.Rhs[i], pf.wmPkgs, wmVars, nonWMVars, idx) {
									if !wmVars[id.Name] {
										wmVars[id.Name] = true
										delete(nonWMVars, id.Name)
										changed = true
									}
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
							} else if isWhatsmeowClientType(stmt.Type, pf.wmPkgs) {
								for _, name := range stmt.Names {
									if !wmVars[name.Name] {
										wmVars[name.Name] = true
										changed = true
									}
								}
							}
							for i, val := range stmt.Values {
								if i < len(stmt.Names) && isWhatsmeowClientExpr(val, pf.wmPkgs, wmVars, nonWMVars, idx) {
									name := stmt.Names[i].Name
									if !wmVars[name] {
										wmVars[name] = true
										changed = true
									}
								}
							}
						}
						return true
					})
				}
			}
			inspectNode(fd, wmVars, nonWMVars)
		}
	}

	return violations
}

func TestWhatsmeowCallsAreStrictlyReadOnly(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	byDir := map[string][]parsedFile{}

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
		dir := filepath.Dir(path)
		byDir[dir] = append(byDir[dir], parsedFile{path: path, file: f})
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}

	for _, files := range byDir {
		for _, v := range checkReadOnlyFiles(fset, files) {
			t.Error(v)
		}
	}
}

func TestReadOnlyGuardCatchesBypassShapes(t *testing.T) {
	cases := map[string]string{
		"renamed struct field": `package p
import "go.mau.fi/whatsmeow"
type c struct { raw *whatsmeow.Client }
func f(x *c) { x.raw.SendAppState(nil, nil) }`,
		"helper returning client": `package p
import "go.mau.fi/whatsmeow"
type c struct { raw *whatsmeow.Client }
func (x *c) get() *whatsmeow.Client { return x.raw }
func f(x *c) { x.get().Logout(nil) }`,
		"embedded client": `package p
import "go.mau.fi/whatsmeow"
type c struct { *whatsmeow.Client }`,
		"chained local alias": `package p
import w "go.mau.fi/whatsmeow"
type c struct { cli *w.Client }
func f(x *c) { a := x.cli; b := a; b.SetDisappearingTimer(nil, 0, 0) }`,
		"appstate import": `package p
import _ "go.mau.fi/whatsmeow/appstate"`,
		"DangerousInternals": `package p
import "go.mau.fi/whatsmeow"
func f(c *whatsmeow.Client) { _ = c.DangerousInternals() }`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, name+".go", src, 0)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			got := checkReadOnlyFiles(fset, []parsedFile{{path: name + ".go", file: f}})
			if len(got) == 0 {
				t.Fatalf("bypass %q was not caught by read-only guard", name)
			}
		})
	}
}
