package handler

import (
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"Orpbal/ent"
	"Orpbal/ent/databasegrant"
	"Orpbal/ent/group"
	"Orpbal/ent/groupmembership"
	"Orpbal/internal/api"
)

// ListGroups returns every group.
func (h *Handler) ListGroups(c *gin.Context) {
	groups, err := h.client.Group.Query().
		Order(ent.Asc(group.FieldID)).
		All(c.Request.Context())
	if err != nil {
		h.fail(c, err, "list groups")
		return
	}
	result := make([]api.Group, 0, len(groups))
	for _, item := range groups {
		result = append(result, toAPIGroup(item))
	}
	c.JSON(http.StatusOK, result)
}

// CreateGroup creates a group.
func (h *Handler) CreateGroup(c *gin.Context, _ api.CreateGroupParams) {
	var req api.CreateGroupRequest
	if !bindJSON(c, &req) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if err := validateGroupName(name); err != nil {
		writeFields(c, map[string]string{"name": err.Error()})
		return
	}
	description := ""
	if req.Description != nil {
		description = strings.TrimSpace(*req.Description)
	}
	created, err := h.client.Group.Create().
		SetName(name).
		SetDescription(description).
		Save(c.Request.Context())
	if err != nil {
		h.fail(c, err, "create group")
		return
	}
	// Creating a group deliberately does not make the platform admin a
	// member. Group membership is what grants database access, so adding the
	// founder here would give admins implicit access to every granted
	// database, contrary to the platform-admin separation rule. The admin
	// explicitly adds members and promotes one of them to leader afterwards.
	c.JSON(http.StatusCreated, toAPIGroup(created))
}

// GetGroup returns a group with its members and grants.
func (h *Handler) GetGroup(c *gin.Context, id api.Id) {
	ctx := c.Request.Context()
	item, err := h.client.Group.Get(ctx, id)
	if err != nil {
		h.fail(c, err, "get group")
		return
	}
	memberships, err := h.client.GroupMembership.Query().
		Where(groupmembership.GroupID(id)).
		WithUser().
		Order(ent.Asc(groupmembership.FieldID)).
		All(ctx)
	if err != nil {
		h.fail(c, err, "get group members")
		return
	}
	grants, err := h.client.DatabaseGrant.Query().
		Where(databasegrant.GroupID(id)).
		Order(ent.Asc(databasegrant.FieldID)).
		All(ctx)
	if err != nil {
		h.fail(c, err, "get group grants")
		return
	}

	members := make([]api.User, 0, len(memberships))
	var leaderID *int
	for _, membership := range memberships {
		if membership.Edges.User != nil {
			members = append(members, toAPIUser(membership.Edges.User))
		}
		if membership.Role == groupmembership.RoleLeader && leaderID == nil {
			id := membership.UserID
			leaderID = &id
		}
	}
	grantList := make([]api.Grant, 0, len(grants))
	for _, grant := range grants {
		grantList = append(grantList, toAPIGrant(grant))
	}

	c.JSON(http.StatusOK, api.GroupDetail{
		Id:          item.ID,
		Name:        item.Name,
		Description: item.Description,
		CreatedAt:   item.CreatedAt,
		UpdatedAt:   item.UpdatedAt,
		LeaderId:    leaderID,
		Members:     members,
		Grants:      grantList,
	})
}

// UpdateGroup changes a group's name or description.
func (h *Handler) UpdateGroup(c *gin.Context, id api.Id, _ api.UpdateGroupParams) {
	var req api.UpdateGroupRequest
	if !bindJSON(c, &req) {
		return
	}
	if req.Name == nil && req.Description == nil {
		writeFields(c, map[string]string{"body": "at least one field is required"})
		return
	}
	update := h.client.Group.UpdateOneID(id)
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if err := validateGroupName(name); err != nil {
			writeFields(c, map[string]string{"name": err.Error()})
			return
		}
		update.SetName(name)
	}
	if req.Description != nil {
		update.SetDescription(strings.TrimSpace(*req.Description))
	}
	updated, err := update.Save(c.Request.Context())
	if err != nil {
		h.fail(c, err, "update group")
		return
	}
	c.JSON(http.StatusOK, toAPIGroup(updated))
}

// DeleteGroup deletes a group, its memberships and its grants.
func (h *Handler) DeleteGroup(c *gin.Context, id api.Id, _ api.DeleteGroupParams) {
	ctx := c.Request.Context()
	if _, err := h.client.Group.Get(ctx, id); err != nil {
		h.fail(c, err, "get group for delete")
		return
	}
	memberships, err := h.client.GroupMembership.Query().
		Where(groupmembership.GroupID(id)).
		All(ctx)
	if err != nil {
		h.fail(c, err, "list members for delete")
		return
	}
	memberIDs := make([]int, 0, len(memberships))
	for _, membership := range memberships {
		memberIDs = append(memberIDs, membership.UserID)
	}

	tx, err := h.client.Tx(ctx)
	if err != nil {
		h.fail(c, err, "begin group delete")
		return
	}
	if _, err := tx.DatabaseGrant.Delete().Where(databasegrant.GroupID(id)).Exec(ctx); err != nil {
		_ = tx.Rollback()
		h.fail(c, err, "delete group grants")
		return
	}
	if _, err := tx.GroupMembership.Delete().Where(groupmembership.GroupID(id)).Exec(ctx); err != nil {
		_ = tx.Rollback()
		h.fail(c, err, "delete group memberships")
		return
	}
	if err := tx.Group.DeleteOneID(id).Exec(ctx); err != nil {
		_ = tx.Rollback()
		h.fail(c, err, "delete group")
		return
	}
	if err := tx.Commit(); err != nil {
		h.fail(c, err, "commit group delete")
		return
	}
	if err := h.sessions.RevokeUsersSessions(ctx, memberIDs...); err != nil {
		h.fail(c, err, "revoke group member sessions")
		return
	}
	c.Status(http.StatusNoContent)
}

// AddGroupMember adds a user to a group idempotently and optionally makes the
// user the group's only leader. Leader changes are transactional so a group
// never ends up with two leaders.
func (h *Handler) AddGroupMember(c *gin.Context, id api.Id, userId api.UserId, params api.AddGroupMemberParams) {
	ctx := c.Request.Context()
	if _, err := h.client.Group.Get(ctx, id); err != nil {
		h.fail(c, err, "get group for membership")
		return
	}
	if _, err := h.client.PlatformUser.Get(ctx, userId); err != nil {
		h.fail(c, err, "get user for membership")
		return
	}

	role := groupmembership.RoleMember
	explicitRole := params.Role != nil
	if explicitRole && *params.Role == api.Leader {
		role = groupmembership.RoleLeader
	}

	tx, err := h.client.Tx(ctx)
	if err != nil {
		h.fail(c, err, "begin membership change")
		return
	}
	if role != groupmembership.RoleLeader {
		// A group must have a designated leader. The first member of a
		// leaderless group becomes leader even when a member role was
		// requested, so a populated group can never be leaderless.
		hasLeader, err := tx.GroupMembership.Query().
			Where(groupmembership.GroupID(id), groupmembership.RoleEQ(groupmembership.RoleLeader)).
			Exist(ctx)
		if err != nil {
			_ = tx.Rollback()
			h.fail(c, err, "check group leader")
			return
		}
		if !hasLeader {
			role = groupmembership.RoleLeader
		}
	}
	if role == groupmembership.RoleLeader {
		if err := tx.GroupMembership.Update().
			Where(
				groupmembership.GroupID(id),
				groupmembership.RoleEQ(groupmembership.RoleLeader),
				groupmembership.UserIDNEQ(userId),
			).
			SetRole(groupmembership.RoleMember).
			Exec(ctx); err != nil {
			_ = tx.Rollback()
			h.fail(c, err, "demote previous leader")
			return
		}
	}

	membership, err := tx.GroupMembership.Query().
		Where(groupmembership.GroupID(id), groupmembership.UserID(userId)).
		Only(ctx)
	switch {
	case ent.IsNotFound(err):
		_, err = tx.GroupMembership.Create().
			SetGroupID(id).
			SetUserID(userId).
			SetRole(role).
			Save(ctx)
	case err == nil && explicitRole:
		err = tx.GroupMembership.UpdateOneID(membership.ID).
			SetRole(role).
			Exec(ctx)
	case err == nil:
		// No explicit role: an existing membership keeps its current role.
	}
	if err != nil {
		_ = tx.Rollback()
		h.fail(c, err, "save membership")
		return
	}
	if err := tx.Commit(); err != nil {
		h.fail(c, err, "commit membership")
		return
	}

	// A new membership or a leader promotion can increase effective access.
	// Invalidate the user's sessions so an old cookie cannot retain it.
	if err := h.sessions.RevokeUserSessions(ctx, userId); err != nil {
		h.fail(c, err, "revoke member sessions")
		return
	}
	c.Status(http.StatusNoContent)
}

// RemoveGroupMember removes a user from a group idempotently.
func (h *Handler) RemoveGroupMember(c *gin.Context, id api.Id, userId api.UserId, _ api.RemoveGroupMemberParams) {
	ctx := c.Request.Context()
	if _, err := h.client.Group.Get(ctx, id); err != nil {
		h.fail(c, err, "get group for membership removal")
		return
	}
	if _, err := h.client.PlatformUser.Get(ctx, userId); err != nil {
		h.fail(c, err, "get user for membership removal")
		return
	}
	tx, err := h.client.Tx(ctx)
	if err != nil {
		h.fail(c, err, "begin membership removal")
		return
	}
	membership, err := tx.GroupMembership.Query().
		Where(groupmembership.GroupID(id), groupmembership.UserID(userId)).
		Only(ctx)
	if ent.IsNotFound(err) {
		_ = tx.Rollback()
		c.Status(http.StatusNoContent)
		return
	}
	if err != nil {
		_ = tx.Rollback()
		h.fail(c, err, "load membership for removal")
		return
	}
	if err := tx.GroupMembership.DeleteOneID(membership.ID).Exec(ctx); err != nil {
		_ = tx.Rollback()
		h.fail(c, err, "delete membership")
		return
	}
	// Never leave a populated group without a designated leader: promote
	// the oldest remaining member when the leader leaves.
	promoted := 0
	if membership.Role == groupmembership.RoleLeader {
		next, err := tx.GroupMembership.Query().
			Where(groupmembership.GroupID(id)).
			Order(ent.Asc(groupmembership.FieldID)).
			First(ctx)
		if err == nil {
			if err := tx.GroupMembership.UpdateOneID(next.ID).
				SetRole(groupmembership.RoleLeader).
				Exec(ctx); err != nil {
				_ = tx.Rollback()
				h.fail(c, err, "promote next leader")
				return
			}
			promoted = next.UserID
		} else if !ent.IsNotFound(err) {
			_ = tx.Rollback()
			h.fail(c, err, "find next leader")
			return
		}
	}
	if err := tx.Commit(); err != nil {
		h.fail(c, err, "commit membership removal")
		return
	}
	revoke := []int{userId}
	if promoted != 0 {
		revoke = append(revoke, promoted)
	}
	if err := h.sessions.RevokeUsersSessions(ctx, revoke...); err != nil {
		h.fail(c, err, "revoke removed member sessions")
		return
	}
	c.Status(http.StatusNoContent)
}

func toAPIGroup(item *ent.Group) api.Group {
	return api.Group{
		Id:          item.ID,
		Name:        item.Name,
		Description: item.Description,
		CreatedAt:   item.CreatedAt,
		UpdatedAt:   item.UpdatedAt,
	}
}

func validateGroupName(name string) error {
	length := utf8.RuneCountInString(name)
	if length < 2 || length > 64 {
		return fmt.Errorf("name must be 2-64 characters")
	}
	return nil
}
