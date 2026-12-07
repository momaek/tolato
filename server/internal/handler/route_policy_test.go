package handler

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// These tests pin the access-control invariants of the HTTP surface. They read
// router.go rather than run it, so every route registered in SetupRouter must
// land in a category below — adding a route forces a decision about who may
// call it.

// Routes reachable with no credential at all. Anything new here is a decision
// about the public attack surface and must be added deliberately.
var publicRoutes = map[string]bool{
	"POST /api/auth/login":        true,
	"GET /api/auth/oidc/status":   true,
	"GET /api/auth/oidc/login":    true,
	"GET /api/auth/oidc/callback": true,
	"POST /api/auth/cli/exchange": true, // guarded by a one-minute single-use code + PKCE
	"GET /install.sh":             true,
	"GET /skill.md":               true,
	"GET /releases/*path":         true,
	"GET /ws/agent":               true, // agent token auth inside the handler
	"GET /ws/chat":                true, // JWT checked in-band (AuthenticateToken)
	"GET /ws/terminal":            true, // JWT checked in-band (AuthenticateToken)
}

// Instance configuration and the permission model are admin-only. API keys are
// the one self-service exception (members manage their own).
var adminOnlyPrefixes = []string{
	"/api/settings",
	"/api/users",
	"/api/user-groups",
	"/api/node-groups",
	"/api/grants",
	"/api/nodes/:id/access",
}

type route struct {
	group, method, path, handler string
}

func (r route) key() string { return r.method + " " + r.path }

var groupPrefix = map[string]string{
	"r":         "",
	"api":       "/api",
	"protected": "/api",
	"admin":     "/api",
	"v1":        "/api/v1",
}

func parseRoutes(t *testing.T) []route {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "router.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var routes []route
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		switch sel.Sel.Name {
		case "GET", "POST", "PUT", "PATCH", "DELETE", "Any":
		default:
			return true
		}
		recv, ok := sel.X.(*ast.Ident)
		if !ok || len(call.Args) < 2 {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok {
			return true
		}
		p, _ := strconv.Unquote(lit.Value)
		prefix, known := groupPrefix[recv.Name]
		if !known {
			t.Errorf("%s: route %q registered on unknown group %q; add it to groupPrefix and decide its policy",
				fset.Position(call.Pos()), p, recv.Name)
			return true
		}
		h := ""
		if hc, ok := call.Args[len(call.Args)-1].(*ast.CallExpr); ok {
			if id, ok := hc.Fun.(*ast.Ident); ok {
				h = id.Name
			}
		}
		routes = append(routes, route{recv.Name, sel.Sel.Name, prefix + p, h})
		return true
	})
	if len(routes) < 20 {
		t.Fatalf("parsed only %d routes from router.go; the parser no longer matches how routes are registered", len(routes))
	}
	return routes
}

func TestRoutePolicy_PublicRoutesAreAllowlisted(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range parseRoutes(t) {
		if r.group == "api" || r.group == "r" {
			seen[r.key()] = true
			if !publicRoutes[r.key()] {
				t.Errorf("%s is reachable without authentication; register it on protected/admin/v1, or add it to publicRoutes with a reason", r.key())
			}
		}
	}
	for k := range publicRoutes {
		if !seen[k] {
			t.Errorf("publicRoutes lists %s but router.go no longer registers it publicly; remove it", k)
		}
	}
}

func TestRoutePolicy_ConfigurationIsAdminOnly(t *testing.T) {
	for _, r := range parseRoutes(t) {
		for _, p := range adminOnlyPrefixes {
			if strings.HasPrefix(r.path, p) && r.group != "admin" {
				t.Errorf("%s is registered on %q; everything under %s must be on the admin group", r.key(), r.group, p)
			}
		}
	}
}

// API keys (and therefore the CLI) never edit node attributes; that capability
// exists only in a web UI session. The only v1 write besides execute/files is a
// key revoking itself.
func TestRoutePolicy_APIKeysCannotEditNodes(t *testing.T) {
	allowedWrites := map[string]bool{
		"POST /api/v1/nodes/:id/execute": true,
		"POST /api/v1/nodes/:id/files":   true,
		"DELETE /api/v1/auth/key":        true,
	}
	for _, r := range parseRoutes(t) {
		if r.group != "v1" || r.method == "GET" {
			continue
		}
		if !allowedWrites[r.key()] {
			t.Errorf("%s: API-key routes may not write anything but execute/files/self-revoke; node attribute edits stay in the web UI", r.key())
		}
	}
}

// Every per-node route an ordinary member or an API key can reach must go
// through requireNodeLevel, which answers 404 for both "no permission" and
// "no such node" so node IDs can't be enumerated.
func TestRoutePolicy_PerNodeRoutesUseTheAuthzGate(t *testing.T) {
	callers := handlersCalling(t, "requireNodeLevel")
	for _, r := range parseRoutes(t) {
		if r.group != "protected" && r.group != "v1" {
			continue
		}
		if !strings.Contains(r.path, "/nodes/:id") {
			continue
		}
		if !callers[r.handler] {
			t.Errorf("%s (%s) is a per-node route without requireNodeLevel; use it so denied and missing nodes both answer 404", r.key(), r.handler)
		}
	}
}

// requireNodeLevel's denial must stay indistinguishable from a missing node.
func TestRoutePolicy_GateDeniesWith404(t *testing.T) {
	src, err := os.ReadFile("authz_gate.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), "StatusForbidden") || strings.Contains(string(src), "forbidden(") {
		t.Error("authz_gate.go must deny with 404 (notFound), never 403: a 403 confirms the node exists")
	}
}

// handlersCalling returns the top-level functions in this package whose body
// calls fn directly.
func handlersCalling(t *testing.T, fn string) map[string]bool {
	t.Helper()
	files, _ := filepath.Glob("*.go")
	sort.Strings(files)
	out := map[string]bool{}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					if id, ok := c.Fun.(*ast.Ident); ok && id.Name == fn {
						out[fd.Name.Name] = true
					}
				}
				return true
			})
		}
	}
	return out
}
