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
	"POST /api/auth/login":          true,
	"POST /api/auth/totp/verify":    true, // guarded by the challenge a correct password earned
	"POST /api/auth/totp/enroll":    true, // same
	"GET /api/auth/oidc/status":     true,
	"GET /api/auth/oidc/login":      true,
	"GET /api/auth/oidc/callback":   true,
	"POST /api/auth/oidc/challenge": true, // guarded by the one-time cookie a completed SSO earned
	"POST /api/auth/cli/exchange":   true, // guarded by a one-minute single-use code + PKCE
	"GET /install.sh":               true,
	"GET /skill.md":                 true,
	"GET /releases/*path":           true,
	"GET /ws/agent":                 true, // agent token auth inside the handler
	"GET /ws/chat":                  true, // JWT checked in-band (AuthenticateToken)
	"GET /ws/terminal":              true, // JWT checked in-band (AuthenticateToken)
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
	"/api/nodes/:id/rotate-secret",
}

type route struct {
	group, method, path, handler string
	adminMW                      bool // middleware.RequireAdmin() is in the handler chain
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
		adminMW := false
		for _, a := range call.Args[1 : len(call.Args)-1] {
			if c, ok := a.(*ast.CallExpr); ok {
				if s, ok := c.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "RequireAdmin" {
					adminMW = true
				}
			}
		}
		routes = append(routes, route{recv.Name, sel.Sel.Name, prefix + p, h, adminMW})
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
// exists only in a web UI session. Every other API-key write is listed here, so
// adding one is a deliberate decision.
var apiKeyWrites = map[string]string{
	"POST /api/v1/nodes/:id/execute":           "run a command (operator; readonly keys refused)",
	"POST /api/v1/nodes/:id/files":             "upload/download (operator)",
	"POST /api/v1/nodes/:id/services/:service": "patato-node service changes (operator, writable key)",
	"POST /api/v1/attestations/verify":         "verifies a proof; stores nothing",
	"POST /api/v1/nodes":                       "enroll a new node; admin-owned keys only",
	"DELETE /api/v1/auth/key":                  "a key revoking itself (tolato auth logout)",
}

// API-key writes that additionally require the key's owner to be an admin.
var apiKeyAdminWrites = map[string]bool{"POST /api/v1/nodes": true}

func TestRoutePolicy_APIKeysCannotEditNodes(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range parseRoutes(t) {
		if r.group != "v1" || r.method == "GET" {
			continue
		}
		seen[r.key()] = true
		if _, ok := apiKeyWrites[r.key()]; !ok {
			t.Errorf("%s: unlisted API-key write; node attribute edits stay in the web UI. If this is intended, add it to apiKeyWrites with a reason", r.key())
		}
		if apiKeyAdminWrites[r.key()] && !r.adminMW {
			t.Errorf("%s must be registered with middleware.RequireAdmin()", r.key())
		}
	}
	for k := range apiKeyWrites {
		if !seen[k] {
			t.Errorf("apiKeyWrites lists %s but router.go no longer registers it; remove it", k)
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
