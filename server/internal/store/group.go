package store

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/momaek/tolato/server/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Creating, editing and deleting a group each commit as a whole, membership and
// audit entry included. The audit argument says who asked and from where.

// groupChange is what an edit did to a group, for the audit log.
type groupChange struct {
	fields         []string // of the group itself
	added, removed []string // member ids
	grantsDeleted  int64
}

// setFields notes which of updates differ from what the group has.
func (c *groupChange) setFields(updates map[string]any, name, description string) {
	if v, ok := updates["name"]; ok && v != name {
		c.fields = append(c.fields, "name")
	}
	if v, ok := updates["description"]; ok && v != description {
		c.fields = append(c.fields, "description")
	}
}

// setMembers notes how after differs from before.
func (c *groupChange) setMembers(before, after []string) {
	c.added, c.removed = missingFrom(before, after), missingFrom(after, before)
}

func (c *groupChange) empty() bool {
	return len(c.fields) == 0 && len(c.added) == 0 && len(c.removed) == 0
}

// record writes the audit entry. what is the event's name in the command.
func (c *groupChange) record(tx *gorm.DB, audit *model.AuditLog, event, what, id, name string) error {
	name = model.AuditText(name)
	command := fmt.Sprintf("[%s] %q %s", what, name, id)
	metadata := map[string]string{"group_id": id, "group_name": name, "changed": strings.Join(c.fields, ",")}
	if len(c.fields) > 0 {
		command += "; changed " + strings.Join(c.fields, ", ")
	}
	for _, m := range []struct {
		key string
		ids []string
	}{{"added", c.added}, {"removed", c.removed}} {
		if len(m.ids) == 0 {
			continue
		}
		// The ids come from the request, and the metadata is indexed: spell them
		// out in the command, which is bounded, and only count them there.
		clean := make([]string, len(m.ids))
		for i, id := range m.ids {
			clean[i] = model.AuditText(id)
		}
		command += fmt.Sprintf("; %s %s", m.key, strings.Join(clean, ", "))
		metadata["members_"+m.key] = strconv.Itoa(len(m.ids))
	}
	if c.grantsDeleted > 0 {
		metadata["grants_deleted"] = strconv.FormatInt(c.grantsDeleted, 10)
		command += fmt.Sprintf("; %d grants deleted with it", c.grantsDeleted)
	}
	audit.Describe(event, command, metadata)
	return createAuditLog(tx, audit)
}

// missingFrom returns the ids that are not in have, sorted and each once.
func missingFrom(have, ids []string) []string {
	known := make(map[string]bool, len(have))
	for _, id := range have {
		known[id] = true
	}
	return slices.DeleteFunc(distinct(ids), func(id string) bool { return known[id] })
}

func distinct(ids []string) []string {
	ids = slices.Clone(ids)
	slices.Sort(ids)
	return slices.Compact(ids)
}

// --- User groups ---

func CreateUserGroup(g *model.UserGroup, memberIDs []string, audit *model.AuditLog) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(g).Error; err != nil {
			return err
		}
		if err := setUserGroupMembers(tx, g.ID, memberIDs); err != nil {
			return err
		}
		var change groupChange
		change.setMembers(nil, memberIDs)
		return change.record(tx, audit, model.EventUserGroupCreated, "user group created", g.ID, g.Name)
	})
}

func GetUserGroupByID(id string) (*model.UserGroup, error) {
	var g model.UserGroup
	if err := DB.First(&g, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &g, nil
}

func ListUserGroups() ([]model.UserGroup, error) {
	var gs []model.UserGroup
	err := DB.Order("name ASC").Find(&gs).Error
	return gs, err
}

// UpdateUserGroup applies updates and, unless memberIDs is nil, makes those the
// only members. An edit that changes nothing leaves no audit entry.
func UpdateUserGroup(id string, updates map[string]any, memberIDs *[]string, audit *model.AuditLog) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var g model.UserGroup
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&g, "id = ?", id).Error; err != nil {
			return err
		}
		var change groupChange
		if len(updates) > 0 {
			change.setFields(updates, g.Name, g.Description)
			if err := tx.Model(&model.UserGroup{}).Where("id = ?", id).Updates(updates).Error; err != nil {
				return err
			}
		}
		if memberIDs != nil {
			var before []string
			if err := tx.Model(&model.UserGroupMember{}).Where("user_group_id = ?", id).Pluck("user_id", &before).Error; err != nil {
				return err
			}
			change.setMembers(before, *memberIDs)
			if err := setUserGroupMembers(tx, id, *memberIDs); err != nil {
				return err
			}
		}
		if change.empty() {
			return nil
		}
		return change.record(tx, audit, model.EventUserGroupUpdated, "user group updated", id, g.Name)
	})
}

// DeleteUserGroup removes the group along with its memberships and any grants
// naming it as the subject — otherwise those grants would keep matching a
// group id that no longer resolves to anyone.
func DeleteUserGroup(id string, audit *model.AuditLog) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var g model.UserGroup
		res := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id).Limit(1).Find(&g)
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		var change groupChange
		if err := tx.Model(&model.UserGroupMember{}).Where("user_group_id = ?", id).Order("user_id").Pluck("user_id", &change.removed).Error; err != nil {
			return err
		}
		if err := tx.Where("user_group_id = ?", id).Delete(&model.UserGroupMember{}).Error; err != nil {
			return err
		}
		grants := tx.Where("subject_type = ? AND subject_id = ?", model.SubjectUserGroup, id).Delete(&model.Grant{})
		if grants.Error != nil {
			return grants.Error
		}
		change.grantsDeleted = grants.RowsAffected
		if err := tx.Where("id = ?", id).Delete(&model.UserGroup{}).Error; err != nil {
			return err
		}
		return change.record(tx, audit, model.EventUserGroupDeleted, "user group deleted", id, g.Name)
	})
}

func setUserGroupMembers(tx *gorm.DB, groupID string, userIDs []string) error {
	if err := tx.Where("user_group_id = ?", groupID).Delete(&model.UserGroupMember{}).Error; err != nil {
		return err
	}
	if len(userIDs) == 0 {
		return nil
	}
	rows := make([]model.UserGroupMember, 0, len(userIDs))
	for _, id := range distinct(userIDs) {
		rows = append(rows, model.UserGroupMember{UserGroupID: groupID, UserID: id})
	}
	return tx.Create(&rows).Error
}

// AddUserToGroup adds one member, ignoring a repeat. Used by the OIDC group
// sync, which re-derives membership on every sign-in.
func AddUserToGroup(groupID, userID string) error {
	row := model.UserGroupMember{UserGroupID: groupID, UserID: userID}
	return DB.Where(row).FirstOrCreate(&row).Error
}

// RemoveUserFromGroup drops one membership.
func RemoveUserFromGroup(groupID, userID string) error {
	return DB.Where("user_group_id = ? AND user_id = ?", groupID, userID).
		Delete(&model.UserGroupMember{}).Error
}

// ListUserGroupMemberIDs returns the user ids in one group.
func ListUserGroupMemberIDs(groupID string) ([]string, error) {
	var ids []string
	err := DB.Model(&model.UserGroupMember{}).Where("user_group_id = ?", groupID).
		Pluck("user_id", &ids).Error
	return ids, err
}

// ListGroupIDsForUser returns the groups a user belongs to.
func ListGroupIDsForUser(userID string) ([]string, error) {
	var ids []string
	err := DB.Model(&model.UserGroupMember{}).Where("user_id = ?", userID).
		Pluck("user_group_id", &ids).Error
	return ids, err
}

// RemoveUserFromAllGroups clears a deleted user's memberships.
func RemoveUserFromAllGroups(tx *gorm.DB, userID string) error {
	return tx.Where("user_id = ?", userID).Delete(&model.UserGroupMember{}).Error
}

// --- Node groups ---

func CreateNodeGroup(g *model.NodeGroup, memberIDs []string, audit *model.AuditLog) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(g).Error; err != nil {
			return err
		}
		if err := setNodeGroupMembers(tx, g.ID, memberIDs); err != nil {
			return err
		}
		var change groupChange
		change.setMembers(nil, memberIDs)
		return change.record(tx, audit, model.EventNodeGroupCreated, "node group created", g.ID, g.Name)
	})
}

func GetNodeGroupByID(id string) (*model.NodeGroup, error) {
	var g model.NodeGroup
	if err := DB.First(&g, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &g, nil
}

func ListNodeGroups() ([]model.NodeGroup, error) {
	var gs []model.NodeGroup
	err := DB.Order("name ASC").Find(&gs).Error
	return gs, err
}

// UpdateNodeGroup applies updates and, unless memberIDs is nil, makes those the
// only members. An edit that changes nothing leaves no audit entry.
func UpdateNodeGroup(id string, updates map[string]any, memberIDs *[]string, audit *model.AuditLog) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var g model.NodeGroup
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&g, "id = ?", id).Error; err != nil {
			return err
		}
		var change groupChange
		if len(updates) > 0 {
			change.setFields(updates, g.Name, g.Description)
			if err := tx.Model(&model.NodeGroup{}).Where("id = ?", id).Updates(updates).Error; err != nil {
				return err
			}
		}
		if memberIDs != nil {
			var before []string
			if err := tx.Model(&model.NodeGroupMember{}).Where("node_group_id = ?", id).Pluck("node_id", &before).Error; err != nil {
				return err
			}
			change.setMembers(before, *memberIDs)
			if err := setNodeGroupMembers(tx, id, *memberIDs); err != nil {
				return err
			}
		}
		if change.empty() {
			return nil
		}
		return change.record(tx, audit, model.EventNodeGroupUpdated, "node group updated", id, g.Name)
	})
}

// DeleteNodeGroup removes the group, its memberships, the grants pointing at
// it, and its use as a registration token's target group.
func DeleteNodeGroup(id string, audit *model.AuditLog) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var g model.NodeGroup
		res := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id).Limit(1).Find(&g)
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		var change groupChange
		if err := tx.Model(&model.NodeGroupMember{}).Where("node_group_id = ?", id).Order("node_id").Pluck("node_id", &change.removed).Error; err != nil {
			return err
		}
		if err := tx.Where("node_group_id = ?", id).Delete(&model.NodeGroupMember{}).Error; err != nil {
			return err
		}
		grants := tx.Where("object_type = ? AND object_id = ?", model.ObjectNodeGroup, id).Delete(&model.Grant{})
		if grants.Error != nil {
			return grants.Error
		}
		change.grantsDeleted = grants.RowsAffected
		if err := tx.Model(&model.RegistrationToken{}).Where("node_group_id = ?", id).
			Update("node_group_id", nil).Error; err != nil {
			return err
		}
		if err := tx.Where("id = ?", id).Delete(&model.NodeGroup{}).Error; err != nil {
			return err
		}
		return change.record(tx, audit, model.EventNodeGroupDeleted, "node group deleted", id, g.Name)
	})
}

func setNodeGroupMembers(tx *gorm.DB, groupID string, nodeIDs []string) error {
	if err := tx.Where("node_group_id = ?", groupID).Delete(&model.NodeGroupMember{}).Error; err != nil {
		return err
	}
	if len(nodeIDs) == 0 {
		return nil
	}
	rows := make([]model.NodeGroupMember, 0, len(nodeIDs))
	for _, id := range distinct(nodeIDs) {
		rows = append(rows, model.NodeGroupMember{NodeGroupID: groupID, NodeID: id})
	}
	return tx.Create(&rows).Error
}

// AddNodeToGroup enrols one node, ignoring a repeat enrolment. Used on agent
// registration, where the same token may bring up many machines.
func AddNodeToGroup(groupID, nodeID string) error {
	return DB.Where(model.NodeGroupMember{NodeGroupID: groupID, NodeID: nodeID}).
		FirstOrCreate(&model.NodeGroupMember{NodeGroupID: groupID, NodeID: nodeID}).Error
}

// ListNodeGroupMemberIDs returns the node ids in one group.
func ListNodeGroupMemberIDs(groupID string) ([]string, error) {
	var ids []string
	err := DB.Model(&model.NodeGroupMember{}).Where("node_group_id = ?", groupID).
		Pluck("node_id", &ids).Error
	return ids, err
}

// ListGroupIDsForNode returns the groups a node belongs to.
func ListGroupIDsForNode(nodeID string) ([]string, error) {
	var ids []string
	err := DB.Model(&model.NodeGroupMember{}).Where("node_id = ?", nodeID).
		Pluck("node_group_id", &ids).Error
	return ids, err
}

// GroupNamesByNode maps node id → group names, for listing views that want to
// show membership without one query per row.
func GroupNamesByNode() (map[string][]string, error) {
	type row struct {
		NodeID string
		Name   string
	}
	var rows []row
	err := DB.Table("node_group_members AS m").
		Select("m.node_id AS node_id, g.name AS name").
		Joins("JOIN node_groups AS g ON g.id = m.node_group_id").
		Order("g.name ASC").Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make(map[string][]string, len(rows))
	for _, r := range rows {
		out[r.NodeID] = append(out[r.NodeID], r.Name)
	}
	return out, nil
}

// GroupIDsByNode maps node id → group ids in a single query, for permission
// evaluation over a whole listing.
func GroupIDsByNode() (map[string][]string, error) {
	var rows []model.NodeGroupMember
	if err := DB.Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string][]string, len(rows))
	for _, r := range rows {
		out[r.NodeID] = append(out[r.NodeID], r.NodeGroupID)
	}
	return out, nil
}
