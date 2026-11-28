package main

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
)

func TestGroupRules(t *testing.T) {
	alice := "27820000001@s.whatsapp.net"
	family := "120363000000000001@g.us"
	community := "120363000000000002@g.us"
	stranger := "27829999999"

	cases := []struct {
		name      string
		path      string
		configure func(cfg *Config)
		body      string
		status    int
		contains  string
	}{
		// Off unless switched on, and read-only wins
		{"create disabled", "/api/create_group", func(cfg *Config) { cfg.EnableGroups = false }, `{"name":"Braai"}`, http.StatusForbidden, "WHATSAPP_MCP_ENABLE_GROUPS"},
		{"link disabled", "/api/link_group", func(cfg *Config) { cfg.EnableGroups = false }, `{"community_jid":"` + community + `","group_jid":"` + family + `"}`, http.StatusForbidden, "WHATSAPP_MCP_ENABLE_GROUPS"},
		{"update disabled", "/api/update_group_participants", func(cfg *Config) { cfg.EnableGroups = false }, `{"group_jid":"` + family + `","action":"add","participants":["27820000001"]}`, http.StatusForbidden, "WHATSAPP_MCP_ENABLE_GROUPS"},
		{"read only", "/api/create_group", func(cfg *Config) { cfg.ReadOnly = true }, `{"name":"Braai"}`, http.StatusForbidden, "read-only"},

		// Creating
		{"no name", "/api/create_group", nil, `{"name":"  ","participants":["27820000001"]}`, http.StatusBadRequest, "name is required"},
		{"long name", "/api/create_group", nil, `{"name":"` + strings.Repeat("é", 101) + `"}`, http.StatusBadRequest, "longer than 100"},
		{"stranger", "/api/create_group", nil, `{"name":"Braai","participants":["` + stranger + `"]}`, http.StatusForbidden, "not in your chats or contacts"},
		{"group as participant", "/api/create_group", nil, `{"name":"Braai","participants":["` + family + `"]}`, http.StatusBadRequest, "not a person"},
		{"bad participant", "/api/create_group", nil, `{"name":"Braai","participants":["bob"]}`, http.StatusBadRequest, "Invalid participant"},
		{"community not a group jid", "/api/create_group", nil, `{"name":"Braai","community_jid":"` + alice + `"}`, http.StatusBadRequest, "@g.us"},
		{"unknown community", "/api/create_group", nil, `{"name":"Braai","community_jid":"120363000000000009@g.us"}`, http.StatusForbidden, "not an existing chat"},
		{"community not on allowlist", "/api/create_group", func(cfg *Config) { cfg.SendAllowlist[family] = true }, `{"name":"Braai","community_jid":"` + community + `"}`, http.StatusForbidden, "allowlist"},
		{"create allowed", "/api/create_group", nil, `{"name":"Braai","participants":["+27 82 000 0001"]}`, http.StatusServiceUnavailable, "Not connected"},
		{"create alone", "/api/create_group", nil, `{"name":"Braai"}`, http.StatusServiceUnavailable, "Not connected"},
		{"create in community", "/api/create_group", nil, `{"name":"Braai","participants":["27820000001"],"community_jid":"` + community + `"}`, http.StatusServiceUnavailable, "Not connected"},

		// Linking
		{"link without community", "/api/link_group", nil, `{"group_jid":"` + family + `"}`, http.StatusBadRequest, "Community is required"},
		{"link without group", "/api/link_group", nil, `{"community_jid":"` + community + `"}`, http.StatusBadRequest, "Group is required"},
		{"link to itself", "/api/link_group", nil, `{"community_jid":"` + family + `","group_jid":"` + family + `"}`, http.StatusBadRequest, "must be different"},
		{"link unknown group", "/api/link_group", nil, `{"community_jid":"` + community + `","group_jid":"120363000000000009@g.us"}`, http.StatusForbidden, "not an existing chat"},
		{"link allowed", "/api/link_group", nil, `{"community_jid":"` + community + `","group_jid":"` + family + `"}`, http.StatusServiceUnavailable, "Not connected"},

		// Adding and removing people
		{"bad action", "/api/update_group_participants", nil, `{"group_jid":"` + family + `","action":"promote","participants":["27820000001"]}`, http.StatusBadRequest, "add\" or \"remove"},
		{"nobody", "/api/update_group_participants", nil, `{"group_jid":"` + family + `","action":"add","participants":[]}`, http.StatusBadRequest, "At least one participant"},
		{"add stranger", "/api/update_group_participants", nil, `{"group_jid":"` + family + `","action":"add","participants":["` + stranger + `"]}`, http.StatusForbidden, "not in your chats or contacts"},
		{"person as group", "/api/update_group_participants", nil, `{"group_jid":"` + alice + `","action":"add","participants":["27820000001"]}`, http.StatusBadRequest, "@g.us"},
		{"add allowed", "/api/update_group_participants", nil, `{"group_jid":"` + family + `","action":"ADD","participants":["27820000001","27820000001@s.whatsapp.net"]}`, http.StatusServiceUnavailable, "Not connected"},
		{"remove allowed", "/api/update_group_participants", nil, `{"group_jid":"` + family + `","action":"remove","participants":["27820000001"]}`, http.StatusServiceUnavailable, "Not connected"},
		{"group on allowlist", "/api/update_group_participants", func(cfg *Config) { cfg.SendAllowlist[family] = true }, `{"group_jid":"` + family + `","action":"remove","participants":["27820000001"]}`, http.StatusServiceUnavailable, "Not connected"},
	}

	for _, c := range cases {
		bridge := newTestBridge(t)
		bridge.cfg.EnableGroups = true
		now := time.Now()
		bridge.store.StoreChat(alice, "Alice", now)
		bridge.store.StoreChat(family, "Family", now)
		bridge.store.StoreChat(community, "Church", now)
		if c.configure != nil {
			c.configure(&bridge.cfg)
		}

		status, response := post(bridge.testServer(), c.path, c.body, nil)
		if status != c.status || !strings.Contains(response.Message, c.contains) {
			t.Errorf("%s: got %d %q, want %d containing %q", c.name, status, response.Message, c.status, c.contains)
		}
		if response.Success {
			t.Errorf("%s: want a refusal, got success", c.name)
		}
	}
}

func TestGroupEndpointsAreGuarded(t *testing.T) {
	bridge := newTestBridge(t)
	bridge.cfg.EnableGroups = true
	handler := bridge.testServer()
	for _, path := range []string{"/api/create_group", "/api/link_group", "/api/update_group_participants"} {
		status, _ := post(handler, path, `{}`, func(r *http.Request) { r.Header.Del("Authorization") })
		if status != http.StatusUnauthorized {
			t.Errorf("%s without token: status %d, want 401", path, status)
		}
		status, _ = post(handler, path, `{}`, func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") })
		if status != http.StatusForbidden {
			t.Errorf("%s from a web page: status %d, want 403", path, status)
		}
	}
}

func TestParticipantResults(t *testing.T) {
	phone := types.NewJID("27820000001", types.DefaultUserServer)
	lid := types.NewJID("99887766", types.HiddenUserServer)
	self := types.NewJID("27820000099", types.DefaultUserServer)

	participants := []types.GroupParticipant{
		{JID: self, PhoneNumber: self, IsSuperAdmin: true},
		{JID: phone, PhoneNumber: phone},
		// Reported by LID, so the phone number is preferred in the result
		{JID: lid, LID: lid, PhoneNumber: types.NewJID("27820000002", types.DefaultUserServer), Error: 403,
			AddRequest: &types.GroupParticipantAddRequest{Code: "abc"}},
		{JID: types.NewJID("27820000003", types.DefaultUserServer), Error: 409},
		{JID: types.NewJID("27820000004", types.DefaultUserServer), Error: 408},
		{JID: types.NewJID("27820000005", types.DefaultUserServer), Error: 500},
	}
	results, failed := participantResults(participants, "add", func(p types.GroupParticipant) bool { return p.JID == self })

	if failed != 4 {
		t.Errorf("failed = %d, want 4", failed)
	}
	want := []ParticipantResult{
		{JID: "27820000001@s.whatsapp.net", Status: "done"},
		{JID: "27820000002@s.whatsapp.net", Status: "invite_needed", Reason: "privacy settings"},
		{JID: "27820000003@s.whatsapp.net", Status: "failed", Reason: "already in the group"},
		{JID: "27820000004@s.whatsapp.net", Status: "failed", Reason: "left the group recently"},
		{JID: "27820000005@s.whatsapp.net", Status: "failed", Reason: "code 500"},
	}
	if len(results) != len(want) {
		t.Fatalf("got %d results, want %d: %+v", len(results), len(want), results)
	}
	for i, w := range want {
		got := results[i]
		if got.JID != w.JID || got.Status != w.Status || !strings.Contains(got.Reason, w.Reason) || (w.Reason == "" && got.Reason != "") {
			t.Errorf("result %d = %+v, want %+v", i, got, w)
		}
	}

	removed, _ := participantResults([]types.GroupParticipant{{JID: phone, Error: 404}}, "remove", nil)
	if !strings.Contains(removed[0].Reason, "not in the group") {
		t.Errorf("remove 404 reason = %q", removed[0].Reason)
	}
}
