package store

import (
	"fmt"
	"strings"

	"github.com/momaek/tolato/server/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// UpsertGrants applies several grants as one unit, so granting a subject five
// node groups either lands whole or not at all — a half-applied set of rules is
// worse than none, because it looks deliberate. Each gets an audit entry of its
// own, made from audit, which says who asked and from where; those are part of
// the unit too.
func UpsertGrants(gs []*model.Grant, audit *model.AuditLog) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		for _, g := range gs {
			oldLevel, err := upsertGrant(tx, g)
			if err != nil {
				return err
			}
			entry := *audit
			change := g.Level
			if oldLevel != "" {
				change = oldLevel + " to " + g.Level
			}
			entry.Describe(model.EventGrantSaved, "[grant saved] "+grantText(g)+": "+change, grantFields(g, oldLevel))
			if err := createAuditLog(tx, &entry); err != nil {
				return err
			}
		}
		return nil
	})
}

// upsertGrant creates the grant, or updates the level if the same subject is
// already granted on the same object, and then returns the level it had. The
// unique index makes "grant again with a different level" an edit rather than a
// duplicate row.
func upsertGrant(db *gorm.DB, g *model.Grant) (oldLevel string, err error) {
	var existing model.Grant
	err = db.Where("subject_type = ? AND subject_id = ? AND object_type = ? AND object_id = ?",
		g.SubjectType, g.SubjectID, g.ObjectType, g.ObjectID).First(&existing).Error
	switch {
	case err == nil:
		g.ID = existing.ID
		g.CreatedAt = existing.CreatedAt
		return existing.Level, db.Model(&model.Grant{}).Where("id = ?", existing.ID).
			Updates(map[string]any{"level": g.Level, "created_by": g.CreatedBy}).Error
	case err == gorm.ErrRecordNotFound:
		return "", db.Create(g).Error
	default:
		return "", err
	}
}

func grantText(g *model.Grant) string {
	return strings.TrimSpace(fmt.Sprintf("%s %s on %s %s", g.SubjectType, g.SubjectID, g.ObjectType, g.ObjectID))
}

func grantFields(g *model.Grant, oldLevel string) map[string]string {
	return map[string]string{
		"grant_id":     g.ID,
		"subject_type": g.SubjectType,
		"subject_id":   g.SubjectID,
		"object_type":  g.ObjectType,
		"object_id":    g.ObjectID,
		"level":        g.Level,
		"old_level":    oldLevel,
	}
}

func ListGrants() ([]model.Grant, error) {
	var gs []model.Grant
	err := DB.Order("created_at DESC").Find(&gs).Error
	return gs, err
}

// DeleteGrant removes a grant along with recording that, or does neither. There
// is nothing to do or record if it doesn't exist.
func DeleteGrant(id string, audit *model.AuditLog) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var g model.Grant
		res := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id).Limit(1).Find(&g)
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		if err := tx.Where("id = ?", id).Delete(&model.Grant{}).Error; err != nil {
			return err
		}
		audit.Describe(model.EventGrantDeleted, "[grant deleted] "+grantText(&g)+": "+g.Level, grantFields(&g, ""))
		return createAuditLog(tx, audit)
	})
}

// DeleteGrantsForSubject drops every grant held by a user or group, called when
// that subject is deleted so no rule outlives the thing it named.
func DeleteGrantsForSubject(tx *gorm.DB, subjectType, subjectID string) error {
	return tx.Where("subject_type = ? AND subject_id = ?", subjectType, subjectID).
		Delete(&model.Grant{}).Error
}

// GrantsForSubjects returns every grant held by the given user and their
// groups. One query, so evaluating a request's permissions is a single round
// trip rather than one per object.
func GrantsForSubjects(userID string, groupIDs []string) ([]model.Grant, error) {
	q := DB.Where("subject_type = ? AND subject_id = ?", model.SubjectUser, userID)
	if len(groupIDs) > 0 {
		q = q.Or("subject_type = ? AND subject_id IN ?", model.SubjectUserGroup, groupIDs)
	}
	var gs []model.Grant
	err := DB.Where(q).Find(&gs).Error
	return gs, err
}
