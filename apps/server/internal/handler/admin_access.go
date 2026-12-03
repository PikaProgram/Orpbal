package handler

import (
	"context"

	"Orpbal/ent/groupmembership"
)

// revokeGroupSessions invalidates every session held by a member of the group.
// Access is recomputed from grants on every request, but revoking here also
// satisfies the session-rotation-on-privilege-change requirement and makes a
// revoked grant take effect immediately even for an already-open SPA tab.
func (h *Handler) revokeGroupSessions(ctx context.Context, groupID int) error {
	memberships, err := h.client.GroupMembership.Query().
		Where(groupmembership.GroupID(groupID)).
		All(ctx)
	if err != nil {
		return err
	}
	userIDs := make([]int, 0, len(memberships))
	for _, membership := range memberships {
		userIDs = append(userIDs, membership.UserID)
	}
	return h.sessions.RevokeUsersSessions(ctx, userIDs...)
}
