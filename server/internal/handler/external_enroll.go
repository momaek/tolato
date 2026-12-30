package handler

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/store"
)

const (
	githubInstallScript = "https://raw.githubusercontent.com/momaek/tolato/main/scripts/install.sh"
	githubReleases      = "https://github.com/momaek/tolato/releases"
)

// safeProxyURL accepts only characters that need no shell quoting: the proxy is
// spliced into a command that runs as root.
var safeProxyURL = regexp.MustCompile(`^https?://[A-Za-z0-9][A-Za-z0-9.-]*(:[0-9]+)?(/[A-Za-z0-9._~/-]*)?$`)

type enrollNodeRequest struct {
	Alias *string `json:"alias"`
	// Group is a node group's id or name. Names are unique, and a caller of this
	// API has no endpoint to look the id up with.
	Group string `json:"group"`
	// ExpiresIn is the token's lifetime in seconds. It can only shorten what
	// security.agent_token_expiry allows; 0 means that setting as it stands.
	ExpiresIn int64 `json:"expires_in"`
	// Proxy is a GitHub proxy to fetch install.sh and the agent through, for
	// machines that can't reach GitHub or this server's mirror well.
	Proxy string `json:"proxy"`
}

type enrollNodeResponse struct {
	Token      string     `json:"token"`
	InstallCmd string     `json:"install_cmd"`
	UserData   string     `json:"user_data"`            // the same install as a cloud-init script
	ExpiresAt  *time.Time `json:"expires_at,omitempty"` // absent when the token never expires
}

// ExternalEnrollNode issues a registration token and the commands that use it:
// the API twin of the web UI's "Add Node", so a machine can be created with the
// agent install already in its user-data.
//
// Like the web route it is admin-only (see the router), and since it lets a new
// machine into the fleet it needs a writable key on top of that.
func ExternalEnrollNode(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if c.GetString("api_key_permission") != model.APIKeyWritable {
			c.JSON(http.StatusForbidden, model.ErrorResponse{Error: "forbidden", Message: "Adding a node requires a writable API key"})
			return
		}

		var req enrollNodeRequest
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
			badRequest(c, "invalid request body")
			return
		}
		// The upper bound keeps the conversion to time.Duration from overflowing.
		if req.ExpiresIn < 0 || req.ExpiresIn > 10*365*24*3600 {
			badRequest(c, "expires_in must be between 0 and ten years, in seconds")
			return
		}
		proxy, ok := normalizeProxy(req.Proxy)
		if !ok {
			badRequest(c, "proxy must be a plain http(s) URL, e.g. https://gh-proxy.org")
			return
		}
		var groupID *string
		if req.Group != "" {
			id, err := findNodeGroupID(req.Group)
			if err != nil {
				internalError(c, "failed to look up node group")
				return
			}
			if id == "" {
				badRequest(c, fmt.Sprintf("no such node group: %s", req.Group))
				return
			}
			groupID = &id
		}

		expiry := tokenLifetime(deps.Config.Security.AgentTokenExpiry, time.Duration(req.ExpiresIn)*time.Second)
		audit, key := auditBy(c, externalSource(c)), c.GetString("api_key_id")
		audit.APIKeyID = &key
		token, err := store.CreateRegistrationToken(req.Alias, groupID, expiry, audit)
		if err != nil {
			internalError(c, "failed to create registration token")
			return
		}

		curlURL, serverArg := publicServerURLs(deps.Config)
		resp := enrollNodeResponse{Token: token.ID}
		resp.InstallCmd, resp.UserData = installCommands(curlURL, serverArg, token.ID, proxy)
		if expiry > 0 {
			resp.ExpiresAt = &token.ExpiresAt
		}
		c.JSON(http.StatusCreated, resp)
	}
}

// installCommands returns the command a person pastes into a shell and the
// equivalent cloud-init user-data script.
//
// user-data already runs as root, and minimal images have no sudo, so the script
// goes without it. pipefail is there because a failed curl would otherwise feed
// bash an empty script and cloud-init would report success.
func installCommands(curlURL, serverArg, token, proxy string) (installCmd, userData string) {
	script, env := curlURL+"/install.sh", ""
	if proxy != "" {
		script = proxy + "/" + githubInstallScript
		env = "TOLATO_DOWNLOAD_BASE=" + proxy + "/" + githubReleases + " "
	}
	run := fmt.Sprintf("%sbash -s -- --token %s --server %s", env, token, serverArg)
	installCmd = fmt.Sprintf("curl -fsSL %s | sudo %s", script, run)
	userData = fmt.Sprintf("#!/bin/bash\nset -eo pipefail\ncurl -fsSL --retry 5 %s | %s\n", script, run)
	return installCmd, userData
}

// normalizeProxy mirrors the web UI's handling: a missing scheme means https and
// trailing slashes are dropped. Empty stays empty, meaning no proxy.
func normalizeProxy(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", true
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	if !safeProxyURL.MatchString(s) {
		return "", false
	}
	return strings.TrimRight(s, "/"), true
}

// tokenLifetime applies a requested lifetime on top of the configured one.
// Non-positive means "never expires" for configured and "unspecified" for
// requested; a request can shorten the configured lifetime but not extend it.
func tokenLifetime(configured, requested time.Duration) time.Duration {
	if requested > 0 && (configured <= 0 || requested < configured) {
		return requested
	}
	return configured
}

// findNodeGroupID resolves a group id or name, returning "" when neither matches.
func findNodeGroupID(ref string) (string, error) {
	groups, err := store.ListNodeGroups()
	if err != nil {
		return "", err
	}
	byName := ""
	for _, g := range groups {
		if g.ID == ref {
			return g.ID, nil
		}
		if g.Name == ref {
			byName = g.ID
		}
	}
	return byName, nil
}
