package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// Limits of the WhatsApp apps
const (
	maxGroupName         = 100
	maxGroupParticipants = 256
)

// CreateGroupRequest is the request body for the create group API
type CreateGroupRequest struct {
	Name         string   `json:"name"`
	Participants []string `json:"participants"`
	// CommunityJID, when set, creates the group inside that community
	CommunityJID string `json:"community_jid,omitempty"`
}

// LinkGroupRequest is the request body for the link group API
type LinkGroupRequest struct {
	CommunityJID string `json:"community_jid"`
	GroupJID     string `json:"group_jid"`
}

// UpdateParticipantsRequest is the request body for the update group participants API
type UpdateParticipantsRequest struct {
	GroupJID     string   `json:"group_jid"`
	Action       string   `json:"action"`
	Participants []string `json:"participants"`
}

// ParticipantResult says what happened to one person in a group change
type ParticipantResult struct {
	JID    string `json:"jid"`
	Status string `json:"status"`
	// Reason explains a status other than done, in words
	Reason string `json:"reason,omitempty"`
}

// GroupResponse is the body of every group API response
type GroupResponse struct {
	Success      bool                `json:"success"`
	Message      string              `json:"message"`
	GroupJID     string              `json:"group_jid,omitempty"`
	Participants []ParticipantResult `json:"participants,omitempty"`
}

func writeGroupJSON(w http.ResponseWriter, response GroupResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(response)
}

// checkGroupsAllowed applies the rules every group change shares
func (b *Bridge) checkGroupsAllowed() *apiError {
	if b.cfg.ReadOnly {
		return refuse(http.StatusForbidden, "Changing groups is disabled: the bridge is running in read-only mode")
	}
	if !b.cfg.EnableGroups {
		return refuse(http.StatusForbidden, "Changing groups is disabled. Set WHATSAPP_MCP_ENABLE_GROUPS=1 for the bridge and the MCP server to enable it")
	}
	return nil
}

// checkGroup returns the JID of a group or community that is already in the chat history
func (b *Bridge) checkGroup(field, text string) (types.JID, *apiError) {
	if strings.TrimSpace(text) == "" {
		return types.EmptyJID, refuse(http.StatusBadRequest, "%s is required", field)
	}
	jid, err := normalizeRecipient(text)
	if err != nil || jid.Server != types.GroupServer {
		return types.EmptyJID, refuse(http.StatusBadRequest, "%s must be a group JID ending in @g.us", field)
	}
	if _, exists := b.store.ChatName(jid.String()); !exists {
		return types.EmptyJID, refuse(http.StatusForbidden, "%s %s is not an existing chat. Only groups and communities already in your history can be changed", field, jid)
	}
	if len(b.cfg.SendAllowlist) > 0 && !b.cfg.SendAllowlist[jid.String()] {
		return types.EmptyJID, refuse(http.StatusForbidden, "%s %s is not on the send allowlist", field, jid)
	}
	return jid, nil
}

// checkParticipants turns phone numbers and JIDs into the people to add or remove.
// Only people already in the chat history or the phone's contacts are accepted, so a
// group can never be filled with strangers' numbers.
func (b *Bridge) checkParticipants(ctx context.Context, texts []string, required bool) ([]types.JID, *apiError) {
	if required && len(texts) == 0 {
		return nil, refuse(http.StatusBadRequest, "At least one participant is required")
	}
	if len(texts) > maxGroupParticipants {
		return nil, refuse(http.StatusBadRequest, "A group can have at most %d participants per request", maxGroupParticipants)
	}
	seen := make(map[types.JID]bool, len(texts))
	jids := make([]types.JID, 0, len(texts))
	for _, text := range texts {
		jid, err := normalizeRecipient(text)
		if err != nil {
			return nil, refuse(http.StatusBadRequest, "Invalid participant %q: %v", text, err)
		}
		if jid.Server != types.DefaultUserServer && jid.Server != types.HiddenUserServer {
			return nil, refuse(http.StatusBadRequest, "Participant %s is not a person", jid)
		}
		if seen[jid] {
			continue
		}
		if !b.knownPerson(ctx, jid) {
			return nil, refuse(http.StatusForbidden, "Participant %s is not in your chats or contacts. Only people you already know can be added or removed", jid)
		}
		seen[jid] = true
		jids = append(jids, jid)
	}
	return jids, nil
}

// knownPerson reports whether someone has a chat in the history or is a contact on the phone
func (b *Bridge) knownPerson(ctx context.Context, jid types.JID) bool {
	if _, exists := b.store.ChatName(jid.String()); exists {
		return true
	}
	if b.client == nil || b.client.Store == nil || b.client.Store.Contacts == nil {
		return false
	}
	contact, err := b.client.Store.Contacts.GetContact(ctx, jid)
	return err == nil && contact.Found
}

// groupInfo fetches a group from WhatsApp, explaining the usual refusals in words
func (b *Bridge) groupInfo(ctx context.Context, jid types.JID) (*types.GroupInfo, *apiError) {
	info, err := b.client.GetGroupInfo(ctx, jid)
	switch {
	case errors.Is(err, whatsmeow.ErrGroupNotFound):
		return nil, refuse(http.StatusNotFound, "Group %s does not exist", jid)
	case errors.Is(err, whatsmeow.ErrNotInGroup):
		return nil, refuse(http.StatusForbidden, "You are not a member of %s", jid)
	case err != nil:
		return nil, refuse(http.StatusBadGateway, "Failed to look up %s: %v", jid, err)
	}
	return info, nil
}

// checkCommunity makes sure a group is a community the owner of this account can link groups into
func (b *Bridge) checkCommunity(ctx context.Context, jid types.JID) (*types.GroupInfo, *apiError) {
	info, refusal := b.groupInfo(ctx, jid)
	if refusal != nil {
		return nil, refusal
	}
	if !info.IsParent {
		return nil, refuse(http.StatusBadRequest, "%s (%s) is a group, not a community", jid, info.Name)
	}
	if !b.isAdmin(info) {
		return nil, refuse(http.StatusForbidden, "You are not an admin of the community %s (%s). Only community admins can add groups to it", jid, info.Name)
	}
	return info, nil
}

// isAdmin reports whether this account is an admin of a group
func (b *Bridge) isAdmin(info *types.GroupInfo) bool {
	if b.client.Store.ID == nil {
		return false
	}
	own := b.client.Store.ID.ToNonAD()
	ownLID := b.client.Store.GetLID().ToNonAD()
	for _, participant := range info.Participants {
		if participant.JID.ToNonAD() == own || participant.PhoneNumber.ToNonAD() == own ||
			(!ownLID.IsEmpty() && (participant.JID.ToNonAD() == ownLID || participant.LID.ToNonAD() == ownLID)) {
			return participant.IsAdmin
		}
	}
	return false
}

// isSelf reports whether a participant is this account
func (b *Bridge) isSelf(participant types.GroupParticipant) bool {
	if b.client.Store.ID == nil {
		return false
	}
	own := b.client.Store.ID.ToNonAD()
	ownLID := b.client.Store.GetLID().ToNonAD()
	for _, jid := range []types.JID{participant.JID, participant.PhoneNumber, participant.LID} {
		if jid.IsEmpty() {
			continue
		}
		if jid.ToNonAD() == own || (!ownLID.IsEmpty() && jid.ToNonAD() == ownLID) {
			return true
		}
	}
	return false
}

// participantResults explains in words what WhatsApp did with each person
func participantResults(participants []types.GroupParticipant, action string, skip func(types.GroupParticipant) bool) ([]ParticipantResult, int) {
	results := make([]ParticipantResult, 0, len(participants))
	failed := 0
	for _, participant := range participants {
		if skip != nil && skip(participant) {
			continue
		}
		jid := participant.JID
		if !participant.PhoneNumber.IsEmpty() {
			jid = participant.PhoneNumber
		}
		result := ParticipantResult{JID: jid.String(), Status: "done"}
		if participant.Error != 0 {
			failed++
			result.Status = "failed"
			result.Reason = participantError(participant, action)
			if participant.AddRequest != nil {
				result.Status = "invite_needed"
			}
		}
		results = append(results, result)
	}
	return results, failed
}

// participantError turns WhatsApp's error code for a person into words
func participantError(participant types.GroupParticipant, action string) string {
	switch participant.Error {
	case 403:
		if participant.AddRequest != nil {
			return "Their privacy settings don't let you add them. WhatsApp offers to send them a private invite instead; do that from the phone"
		}
		return "WhatsApp did not allow it (code 403)"
	case 404:
		if action == "remove" {
			return "They are not in the group"
		}
		return "They are not on WhatsApp"
	case 408:
		return "They left the group recently and cannot be added back yet"
	case 409:
		if action == "add" {
			return "They are already in the group"
		}
		return "WhatsApp refused it (code 409)"
	default:
		return fmt.Sprintf("WhatsApp refused it (code %d)", participant.Error)
	}
}

func decodeRequest(w http.ResponseWriter, r *http.Request, into interface{}) bool {
	if err := json.NewDecoder(r.Body).Decode(into); err != nil {
		writeError(w, refuse(http.StatusBadRequest, "Invalid request format"))
		return false
	}
	return true
}

// Handler for creating groups
func (b *Bridge) handleCreateGroup(w http.ResponseWriter, r *http.Request) {
	var req CreateGroupRequest
	if !decodeRequest(w, r, &req) {
		return
	}
	if refusal := b.checkGroupsAllowed(); refusal != nil {
		writeError(w, refusal)
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeError(w, refuse(http.StatusBadRequest, "Group name is required"))
		return
	}
	if utf8.RuneCountInString(name) > maxGroupName {
		writeError(w, refuse(http.StatusBadRequest, "Group name is longer than %d characters", maxGroupName))
		return
	}

	var community types.JID
	if strings.TrimSpace(req.CommunityJID) != "" {
		var refusal *apiError
		if community, refusal = b.checkGroup("Community", req.CommunityJID); refusal != nil {
			writeError(w, refusal)
			return
		}
	}

	participants, refusal := b.checkParticipants(r.Context(), req.Participants, false)
	if refusal != nil {
		writeError(w, refusal)
		return
	}

	if !b.client.IsConnected() {
		writeError(w, refuse(http.StatusServiceUnavailable, "Not connected to WhatsApp"))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	communityName := ""
	if !community.IsEmpty() {
		info, refusal := b.checkCommunity(ctx, community)
		if refusal != nil {
			writeError(w, refusal)
			return
		}
		communityName = info.Name
	}

	createRequest := whatsmeow.ReqCreateGroup{Name: name, Participants: participants}
	createRequest.LinkedParentJID = community
	info, err := b.client.CreateGroup(ctx, createRequest)
	if err != nil {
		writeError(w, refuse(http.StatusBadGateway, "Failed to create the group: %v", err))
		return
	}

	// Record the group now, so messages can be sent to it straight away
	b.storeLock.Lock()
	if err := b.store.StoreChat(info.JID.String(), name, time.Now()); err != nil {
		b.logger.Warnf("Failed to store new group: %v", err)
	}
	b.storeLock.Unlock()

	results, failed := participantResults(info.Participants, "add", b.isSelf)
	message := fmt.Sprintf("Created group %q", name)
	if communityName != "" {
		message += fmt.Sprintf(" in the community %q", communityName)
	}
	if failed > 0 {
		message += fmt.Sprintf(". %d of %d people could not be added", failed, len(participants))
	}
	writeGroupJSON(w, GroupResponse{Success: true, Message: message, GroupJID: info.JID.String(), Participants: results})
}

// Handler for linking an existing group into a community
func (b *Bridge) handleLinkGroup(w http.ResponseWriter, r *http.Request) {
	var req LinkGroupRequest
	if !decodeRequest(w, r, &req) {
		return
	}
	if refusal := b.checkGroupsAllowed(); refusal != nil {
		writeError(w, refusal)
		return
	}

	community, refusal := b.checkGroup("Community", req.CommunityJID)
	if refusal != nil {
		writeError(w, refusal)
		return
	}
	group, refusal := b.checkGroup("Group", req.GroupJID)
	if refusal != nil {
		writeError(w, refusal)
		return
	}
	if community == group {
		writeError(w, refuse(http.StatusBadRequest, "The community and the group must be different"))
		return
	}

	if !b.client.IsConnected() {
		writeError(w, refuse(http.StatusServiceUnavailable, "Not connected to WhatsApp"))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	communityInfo, refusal := b.checkCommunity(ctx, community)
	if refusal != nil {
		writeError(w, refusal)
		return
	}
	groupInfo, refusal := b.groupInfo(ctx, group)
	if refusal != nil {
		writeError(w, refusal)
		return
	}
	switch {
	case groupInfo.IsParent:
		writeError(w, refuse(http.StatusBadRequest, "%s (%s) is a community; only groups can be added to a community", group, groupInfo.Name))
		return
	case groupInfo.LinkedParentJID == community:
		writeGroupJSON(w, GroupResponse{Success: true, Message: fmt.Sprintf("%q is already in the community %q", groupInfo.Name, communityInfo.Name), GroupJID: group.String()})
		return
	case !groupInfo.LinkedParentJID.IsEmpty():
		writeError(w, refuse(http.StatusConflict, "%q is already in another community (%s). Remove it from that community first", groupInfo.Name, groupInfo.LinkedParentJID))
		return
	case !b.isAdmin(groupInfo):
		writeError(w, refuse(http.StatusForbidden, "You are not an admin of %q. Only its admins can add it to a community", groupInfo.Name))
		return
	}

	if err := b.client.LinkGroup(ctx, community, group); err != nil {
		writeError(w, refuse(http.StatusBadGateway, "Failed to add %q to the community: %v", groupInfo.Name, err))
		return
	}
	writeGroupJSON(w, GroupResponse{Success: true, Message: fmt.Sprintf("Added %q to the community %q", groupInfo.Name, communityInfo.Name), GroupJID: group.String()})
}

// Handler for adding people to a group or removing them
func (b *Bridge) handleUpdateParticipants(w http.ResponseWriter, r *http.Request) {
	var req UpdateParticipantsRequest
	if !decodeRequest(w, r, &req) {
		return
	}
	if refusal := b.checkGroupsAllowed(); refusal != nil {
		writeError(w, refusal)
		return
	}

	var action whatsmeow.ParticipantChange
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "add":
		action = whatsmeow.ParticipantChangeAdd
	case "remove":
		action = whatsmeow.ParticipantChangeRemove
	default:
		writeError(w, refuse(http.StatusBadRequest, "Action must be \"add\" or \"remove\""))
		return
	}

	group, refusal := b.checkGroup("Group", req.GroupJID)
	if refusal != nil {
		writeError(w, refusal)
		return
	}
	participants, refusal := b.checkParticipants(r.Context(), req.Participants, true)
	if refusal != nil {
		writeError(w, refusal)
		return
	}

	if !b.client.IsConnected() {
		writeError(w, refuse(http.StatusServiceUnavailable, "Not connected to WhatsApp"))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	info, refusal := b.groupInfo(ctx, group)
	if refusal != nil {
		writeError(w, refusal)
		return
	}
	if info.IsParent {
		writeError(w, refuse(http.StatusBadRequest, "%s (%s) is a community. Change the members of one of its groups instead", group, info.Name))
		return
	}
	if !b.isAdmin(info) {
		writeError(w, refuse(http.StatusForbidden, "You are not an admin of %q. Only its admins can add or remove people", info.Name))
		return
	}

	changed, err := b.client.UpdateGroupParticipants(ctx, group, participants, action)
	if err != nil {
		writeError(w, refuse(http.StatusBadGateway, "Failed to %s people in %q: %v", action, info.Name, err))
		return
	}

	results, failed := participantResults(changed, string(action), nil)
	verb := map[whatsmeow.ParticipantChange]string{whatsmeow.ParticipantChangeAdd: "Added", whatsmeow.ParticipantChangeRemove: "Removed"}[action]
	preposition := map[whatsmeow.ParticipantChange]string{whatsmeow.ParticipantChangeAdd: "to", whatsmeow.ParticipantChangeRemove: "from"}[action]
	message := fmt.Sprintf("%s %d of %d people %s %q", verb, len(participants)-failed, len(participants), preposition, info.Name)
	writeGroupJSON(w, GroupResponse{Success: failed < len(participants), Message: message, GroupJID: group.String(), Participants: results})
}
