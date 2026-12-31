package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/momaek/tolato/server/internal/authz"
	"github.com/momaek/tolato/server/internal/middleware"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/security"
	"github.com/momaek/tolato/server/internal/store"
)

// External API — /api/v1/

// externalSource labels an audit row by how the v1 API was reached, so the
// audit view can tell a `tolato` CLI invocation from a bare HTTP client. It is
// a display hint taken from a client-controlled header — never an authorization
// input.
func externalSource(c *gin.Context) string {
	if strings.HasPrefix(c.GetHeader("User-Agent"), "tolato-cli/") {
		return "cli"
	}
	return "api"
}

type ExecuteCommandRequest struct {
	Command string `json:"command" binding:"required"`
	Timeout int    `json:"timeout"`
	Confirm bool   `json:"confirm"`
	// Metadata is stored on the audit row as-is, for callers acting on behalf
	// of someone or something to find their calls again. See validateMetadata.
	Metadata map[string]string `json:"metadata"`
	// RedactOutput keeps stdout/stderr out of the audit row: the caller still
	// gets them in the response, the row records only their length and sha256.
	RedactOutput bool `json:"redact_output"`
}

// ExternalListNodes returns the nodes the API key's owner may see.
func ExternalListNodes(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		visibleIDs, unrestricted, err := authz.VisibleNodeIDs(subjectOf(c))
		if err != nil {
			internalError(c, "failed to check permissions")
			return
		}
		if !unrestricted && len(visibleIDs) == 0 {
			c.JSON(http.StatusOK, []model.NodeListItem{})
			return
		}

		nodes, err := store.ListExternalNodesScoped(c.Query("name"), c.Query("ip"), visibleIDs, unrestricted)
		if err != nil {
			c.JSON(http.StatusInternalServerError, model.ErrorResponse{Error: "db_error", Message: "Failed to list nodes"})
			return
		}

		items := make([]model.NodeListItem, 0, len(nodes))
		for _, n := range nodes {
			item := model.NodeListItem{
				ID:            n.ID,
				Name:          n.Name,
				Alias:         n.Alias,
				IP:            n.IP,
				CountryCode:   n.CountryCode,
				City:          n.City,
				ASN:           n.ASN,
				Status:        n.Status,
				OS:            n.OS,
				CPUCores:      n.CPUCores,
				MemoryTotalMB: n.MemoryTotalMB,
				DiskTotalGB:   n.DiskTotalGB,
			}
			if metrics := deps.NodeManager.GetMetrics(n.ID); metrics != nil {
				item.CPU = &metrics.CPU
				item.Memory = &metrics.Memory
				item.Disk = &metrics.Disk
			}
			item.LastHeartbeat = n.LastHeartbeat
			items = append(items, item)
		}
		c.JSON(http.StatusOK, items)
	}
}

// ExternalGetNode returns node detail for external API.
func ExternalGetNode(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("id")
		if !requireNodeLevel(c, id, model.LevelViewer) {
			return
		}
		n, err := store.GetNodeByID(id)
		if err != nil {
			c.JSON(http.StatusNotFound, model.ErrorResponse{Error: "not_found", Message: "Node not found"})
			return
		}

		detail := model.NodeDetail{
			ID:            n.ID,
			Name:          n.Name,
			Alias:         n.Alias,
			IP:            n.IP,
			CountryCode:   n.CountryCode,
			City:          n.City,
			ASN:           n.ASN,
			OS:            n.OS,
			Kernel:        n.Kernel,
			AgentVersion:  n.AgentVersion,
			CPUCores:      n.CPUCores,
			MemoryTotalMB: n.MemoryTotalMB,
			DiskTotalGB:   n.DiskTotalGB,
			Status:        n.Status,
			LastHeartbeat: n.LastHeartbeat,
			CreatedAt:     n.CreatedAt,
		}
		if metrics := deps.NodeManager.GetMetrics(n.ID); metrics != nil {
			detail.Metrics = metrics
		}
		c.JSON(http.StatusOK, detail)
	}
}

// ExternalExecuteCommand runs a command on a node for external API.
func ExternalExecuteCommand(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		nodeID := c.Param("id")
		permission := c.GetString("api_key_permission")
		apiKeyID := c.GetString("api_key_id")

		// A key's reach is the intersection of its own tier and its owner's
		// permissions: readonly never executes, and writable only executes where
		// the owner personally holds operator.
		if permission != model.APIKeyWritable {
			c.JSON(http.StatusForbidden, model.ErrorResponse{
				Error:   "forbidden",
				Message: "Read-only API keys cannot execute commands",
			})
			return
		}
		if !requireNodeLevel(c, nodeID, model.LevelOperator) {
			return
		}

		var req ExecuteCommandRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, model.ErrorResponse{Error: "invalid_request", Message: err.Error()})
			return
		}

		if req.Timeout <= 0 {
			req.Timeout = 60
		}
		if err := validateMetadata(req.Metadata); err != nil {
			c.JSON(http.StatusBadRequest, model.ErrorResponse{Error: "invalid_request", Message: err.Error()})
			return
		}

		// Check sensitive operation
		checker := security.NewChecker(deps.Settings)
		if checker.IsSensitive(req.Command) && !req.Confirm {
			c.JSON(http.StatusConflict, model.ErrorResponse{
				Error:   "sensitive_operation",
				Message: "This command requires confirmation. Set confirm: true to proceed.",
			})
			return
		}

		// Check blacklist
		if checker.IsBlacklisted(req.Command) {
			c.JSON(http.StatusForbidden, model.ErrorResponse{
				Error:   "blacklisted",
				Message: "This command is blacklisted",
			})
			return
		}

		// Get node info for audit
		n, err := store.GetNodeByID(nodeID)
		if err != nil {
			c.JSON(http.StatusNotFound, model.ErrorResponse{Error: "not_found", Message: "Node not found"})
			return
		}

		// Execute
		ctx, cancel := context.WithTimeout(c.Request.Context(), time.Duration(req.Timeout+30)*time.Second)
		defer cancel()

		result, err := deps.NodeManager.ExecuteCommand(ctx, nodeID, req.Command, req.Timeout)
		if err != nil {
			// Log failed attempt
			_ = store.CreateAuditLog(&model.AuditLog{
				NodeID:   nodeID,
				NodeName: n.Name,
				UserID:   middleware.CurrentUserID(c),
				Actor:    middleware.CurrentUsername(c),
				Command:  req.Command,
				Source:   externalSource(c),
				SourceIP: middleware.SourceIP(c),
				APIKeyID: &apiKeyID,
				Metadata: req.Metadata,
			})
			c.JSON(http.StatusInternalServerError, model.ErrorResponse{
				Error:   "execution_failed",
				Message: err.Error(),
			})
			return
		}

		// Audit log
		entry := &model.AuditLog{
			NodeID:     nodeID,
			NodeName:   n.Name,
			UserID:     middleware.CurrentUserID(c),
			Actor:      middleware.CurrentUsername(c),
			Command:    req.Command,
			ExitCode:   &result.ExitCode,
			DurationMS: &result.DurationMS,
			Confirmed:  req.Confirm,
			Source:     externalSource(c),
			SourceIP:   middleware.SourceIP(c),
			APIKeyID:   &apiKeyID,
			Metadata:   req.Metadata,
		}
		if req.RedactOutput {
			entry.StdoutDigest = model.DigestOutput(result.Stdout)
			entry.StderrDigest = model.DigestOutput(result.Stderr)
		} else {
			stdout, stderr := result.Stdout, result.Stderr
			entry.Stdout, entry.Stderr = &stdout, &stderr
		}
		// The row id lets the caller link straight to its entry on the audit
		// page (/audit?id=). null if the row could not be written: the command
		// has run either way, so that is not a reason to fail the call, and
		// CreateAuditLog has logged it.
		var auditID *uint
		if err := store.CreateAuditLog(entry); err == nil {
			auditID = &entry.ID
		}

		c.JSON(http.StatusOK, gin.H{
			"id":          auditID,
			"node_id":     nodeID,
			"command":     req.Command,
			"exit_code":   result.ExitCode,
			"stdout":      result.Stdout,
			"stderr":      result.Stderr,
			"duration_ms": result.DurationMS,
		})
	}
}

// VerifyLLMSettings verifies LLM API configuration and returns available models.
// Accepts an optional body {api_base_url, api_key} so the user can verify form values
// before saving. Empty fields fall back to stored settings, which lets the UI omit
// the masked api_key when it hasn't been edited.
func VerifyLLMSettings(deps *Deps) gin.HandlerFunc {
	type verifyReq struct {
		APIBaseURL string `json:"api_base_url"`
		APIKey     string `json:"api_key"`
	}
	return func(c *gin.Context) {
		var req verifyReq
		_ = c.ShouldBindJSON(&req)

		stored := deps.Settings.LLM()
		baseURL := strings.TrimSpace(req.APIBaseURL)
		if baseURL == "" {
			baseURL = stored.APIBaseURL
		}
		apiKey := strings.TrimSpace(req.APIKey)
		if apiKey == "" {
			apiKey = stored.APIKey
		}

		if baseURL == "" || apiKey == "" {
			c.JSON(http.StatusBadRequest, model.ErrorResponse{
				Error:   "incomplete_config",
				Message: "API base URL and API key are required",
			})
			return
		}

		// Normalize so users can paste the URL with or without `/v1`. The chat
		// client applies the same normalization at llm.ClientConfig build time.
		baseURL = normalizeLLMBaseURL(baseURL)

		client := &http.Client{Timeout: 10 * time.Second}
		httpReq, err := http.NewRequestWithContext(c.Request.Context(), "GET", baseURL+"/models", nil)
		if err != nil {
			c.JSON(http.StatusBadRequest, model.ErrorResponse{Error: "invalid_url", Message: err.Error()})
			return
		}
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)

		resp, err := client.Do(httpReq)
		if err != nil {
			c.JSON(http.StatusBadGateway, model.ErrorResponse{
				Error:   "connection_failed",
				Message: "Failed to connect to LLM API: " + err.Error(),
			})
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode != 200 {
			c.JSON(http.StatusBadGateway, model.ErrorResponse{
				Error:   "api_error",
				Message: "LLM API returned status " + resp.Status,
			})
			return
		}

		var result struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			// 200 with non-JSON (likely the wrong endpoint hit a SPA / 404 page).
			// Don't claim success.
			c.JSON(http.StatusBadGateway, model.ErrorResponse{
				Error:   "invalid_response",
				Message: "LLM API returned non-JSON response",
			})
			return
		}

		models := make([]string, 0, len(result.Data))
		for _, m := range result.Data {
			models = append(models, m.ID)
		}

		// Cache the model list so the chat UI can populate the dropdown without
		// hitting the upstream API on every page open.
		if b, err := json.Marshal(models); err == nil {
			_ = store.SetSetting("llm.cached_models", string(b))
		}

		// Field name `success` matches the frontend VerifyLLMResponse type.
		c.JSON(http.StatusOK, gin.H{"success": true, "models": models})
	}
}

// GetLLMModels returns the cached list of models from the last successful verify.
func GetLLMModels(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		models := []string{}
		if s, err := store.GetSetting("llm.cached_models"); err == nil {
			_ = json.Unmarshal([]byte(s.Value), &models)
		}
		c.JSON(http.StatusOK, gin.H{"models": models})
	}
}

// ListNodeCommands returns command execution history for a specific node.
func ListNodeCommands(deps *Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		nodeID := c.Param("id")
		if !requireNodeLevel(c, nodeID, model.LevelViewer) {
			return
		}
		var query model.PaginationQuery
		if err := c.ShouldBindQuery(&query); err != nil {
			query.Page = 1
			query.PageSize = 20
		}
		if query.Page < 1 {
			query.Page = 1
		}
		if query.PageSize < 1 || query.PageSize > 100 {
			query.PageSize = 20
		}

		logs, total, err := store.ListAuditLogs(query.Page, query.PageSize, store.AuditLogFilter{NodeID: &nodeID})
		if err != nil {
			c.JSON(http.StatusInternalServerError, model.ErrorResponse{Error: "db_error", Message: "Failed to list commands"})
			return
		}

		items := make([]model.AuditLogItem, 0, len(logs))
		for _, l := range logs {
			items = append(items, auditLogItem(l))
		}

		totalPages := int(total) / query.PageSize
		if int(total)%query.PageSize > 0 {
			totalPages++
		}

		c.JSON(http.StatusOK, model.PaginatedResponse{
			Items:      items,
			Total:      int(total),
			Page:       query.Page,
			PageSize:   query.PageSize,
			TotalPages: totalPages,
		})
	}
}
