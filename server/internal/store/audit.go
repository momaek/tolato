package store

import (
	"encoding/json"
	"fmt"
	stdlog "log"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/momaek/tolato/server/internal/model"
	"gorm.io/gorm"
)

// What one audit row may hold, in bytes. Longer values keep their two ends
// around a marker with the original length and sha256 (model.ClipOutput).
const (
	maxAuditOutput = 1 << 20
	// The longest command Linux lets the agent pass to `sh -c`; a longer one
	// can only have failed.
	maxAuditCommand = 128 << 10
)

// How much of command, stdout and stderr a query returns, in characters. A page
// of rows gets previews. A query for one row by id gets all of it: the limit is
// above anything CreateAuditLog writes and only cuts rows that predate it.
const (
	auditPreviewChars = 8 << 10
	auditDetailChars  = maxAuditOutput + 4<<10
)

// CreateAuditLog creates a new audit log entry, clipping oversized fields. A
// failure is always logged here, so that a caller whose action can't be undone
// any more may ignore the error without the gap going unnoticed.
func CreateAuditLog(log *model.AuditLog) error {
	err := DB.Transaction(func(tx *gorm.DB) error { return createAuditLog(tx, log) })
	if err != nil {
		// Not the command: it may hold a secret, and the server log has other
		// readers than the audit log.
		stdlog.Printf("[audit] LOST ENTRY node=%q user=%q source=%q source_ip=%q: %v",
			log.NodeID, log.UserID, log.Source, log.SourceIP, err)
	}
	return err
}

// createAuditLog writes the entry inside tx, for a caller whose change must not
// happen unrecorded.
func createAuditLog(tx *gorm.DB, log *model.AuditLog) error {
	log.Command = model.ClipOutput(log.Command, maxAuditCommand)
	for _, output := range []**string{&log.Stdout, &log.Stderr} {
		// Repoint rather than write through: the caller still needs the original.
		if *output != nil && len(**output) > maxAuditOutput {
			clipped := model.ClipOutput(**output, maxAuditOutput)
			*output = &clipped
		}
	}
	sanitizeAuditLog(log)

	// Coordinate per-node commit order with polling watermarks. A sequence ID
	// alone is not a commit watermark: another transaction can commit a larger
	// ID while this insert is still in flight. Transaction-scoped locks work
	// across server instances and only serialize writes for the same node.
	// Rows without a node have no such feed, and making every login wait for
	// the last would let anyone who guesses passwords hold up the rest.
	if log.NodeID != "" {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", "tolato.audit."+log.NodeID).Error; err != nil {
			return err
		}
	}
	return tx.Create(log).Error
}

// storable replaces what PostgreSQL refuses in text and jsonb: NUL, and bytes
// that are not UTF-8. Either would otherwise fail the insert, and so let anyone
// who can put one into a command or its output keep it out of the audit log.
func storable(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "\u2400")
}

// sanitizeAuditLog makes every text of the entry storable, and names the fields
// it had to change under model.AuditSanitized. Like clipping, it leaves alone
// what the caller's pointers and maps refer to.
func sanitizeAuditLog(log *model.AuditLog) {
	var changed []string
	clean := func(field, s string) string {
		out := storable(s)
		if out != s {
			changed = append(changed, field)
		}
		return out
	}
	log.NodeID = clean("node_id", log.NodeID)
	log.NodeName = clean("node_name", log.NodeName)
	log.UserID = clean("user_id", log.UserID)
	log.Actor = clean("actor", log.Actor)
	log.Command = clean("command", log.Command)
	log.Source = clean("source", log.Source)
	log.SourceIP = clean("source_ip", log.SourceIP)
	for _, f := range []struct {
		name  string
		value **string
	}{{"stdout", &log.Stdout}, {"stderr", &log.Stderr}, {"api_key_id", &log.APIKeyID}} {
		if *f.value != nil {
			if out := clean(f.name, **f.value); out != **f.value {
				*f.value = &out
			}
		}
	}

	metadataChanged := false
	for k, v := range log.Metadata {
		metadataChanged = metadataChanged || storable(k) != k || storable(v) != v
	}
	if metadataChanged {
		changed = append(changed, "metadata")
	}
	if len(changed) == 0 {
		return
	}
	// In a fixed order, so that keys which become equal don't do so at random.
	keys := make([]string, 0, len(log.Metadata))
	for k := range log.Metadata {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	metadata := make(map[string]string, len(keys)+1)
	for _, k := range keys {
		metadata[storable(k)] = storable(log.Metadata[k])
	}
	metadata[model.AuditSanitized] = strings.Join(changed, ",")
	log.Metadata = metadata
}

// AuditLogFilter narrows an audit log listing. Nil and empty fields don't
// filter.
type AuditLogFilter struct {
	ID       *uint
	NodeID   *string
	Keyword  *string
	From, To *time.Time
	// Metadata matches rows tagged with every one of these pairs, exactly.
	Metadata map[string]string
	// NodesOnly leaves out rows about accounts and credentials, which name no
	// node.
	NodesOnly bool
}

// ListAuditLogs returns paginated audit logs with optional filters. Rows whose
// command or output was cut short have Truncated set; filter by ID for the rest.
func ListAuditLogs(page, pageSize int, f AuditLogFilter) ([]model.AuditLog, int64, error) {
	return ListAuditLogsScoped(page, pageSize, f, nil, true)
}

// ListAuditLogsScoped is ListAuditLogs restricted to a set of node ids.
// unrestricted skips the restriction (admins, and grants on "all").
func ListAuditLogsScoped(page, pageSize int, f AuditLogFilter, visibleNodeIDs []string, unrestricted bool) ([]model.AuditLog, int64, error) {
	var total int64
	query := DB.Model(&model.AuditLog{})

	if !unrestricted {
		query = query.Where("node_id IN ?", visibleNodeIDs)
	}
	if f.NodesOnly {
		query = query.Where("node_id <> ''")
	}
	if f.ID != nil {
		query = query.Where("id = ?", *f.ID)
	}
	if f.NodeID != nil && *f.NodeID != "" {
		query = query.Where("node_id = ?", *f.NodeID)
	}
	if f.Keyword != nil && *f.Keyword != "" {
		query = query.Where("command LIKE ?", "%"+*f.Keyword+"%")
	}
	if f.From != nil {
		query = query.Where("created_at >= ?", *f.From)
	}
	if f.To != nil {
		query = query.Where("created_at <= ?", *f.To)
	}
	if len(f.Metadata) > 0 {
		// Containment rather than one ->> per key, so the GIN index applies.
		b, err := json.Marshal(f.Metadata)
		if err != nil {
			return nil, 0, err
		}
		query = query.Where("metadata @> ?::jsonb", string(b))
	}

	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	limit := auditPreviewChars
	if f.ID != nil {
		limit = auditDetailChars
	}
	columns, err := auditColumns(limit)
	if err != nil {
		return nil, 0, err
	}

	// Pick the page by id first. Selecting the output in the same query could
	// make the database read it for every matching row before sorting.
	pageIDs := query.Select("id").Order("created_at DESC, id DESC").Offset((page - 1) * pageSize).Limit(pageSize)
	var logs []model.AuditLog
	if err := DB.Select(columns).Where("id IN (?)", pageIDs).Order("created_at DESC, id DESC").Find(&logs).Error; err != nil {
		return nil, 0, err
	}
	for i := range logs {
		l := &logs[i]
		for _, s := range []*string{&l.Command, l.Stdout, l.Stderr} {
			if s != nil && cutToChars(s, limit) {
				l.Truncated = true
			}
		}
	}
	return logs, total, nil
}

// auditColumns lists every column of audit_logs, with the unbounded ones cut
// down in the database so that a huge value never reaches this process. They
// come back one character over limit if there was more; see cutToChars.
func auditColumns(limit int) ([]string, error) {
	stmt := &gorm.Statement{DB: DB}
	if err := stmt.Parse(&model.AuditLog{}); err != nil {
		return nil, err
	}
	columns := make([]string, 0, len(stmt.Schema.DBNames))
	for _, name := range stmt.Schema.DBNames {
		switch name {
		case "command", "stdout", "stderr":
			name = fmt.Sprintf("SUBSTR(%s, 1, %d) AS %s", name, limit+1, name)
		}
		columns = append(columns, name)
	}
	return columns, nil
}

// cutToChars shortens *s to limit characters and reports whether it had to.
func cutToChars(s *string, limit int) bool {
	if len(*s) <= limit || utf8.RuneCountInString(*s) <= limit {
		return false
	}
	n := 0
	for i := range *s {
		if n == limit {
			*s = (*s)[:i]
			break
		}
		n++
	}
	return true
}
