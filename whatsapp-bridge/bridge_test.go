package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	waLog "go.mau.fi/whatsmeow/util/log"
)

const testToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func newTestBridge(t *testing.T) *Bridge {
	t.Helper()
	storeDir := filepath.Join(t.TempDir(), "store")
	store, err := NewMessageStore(storeDir)
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	return &Bridge{
		cfg: Config{
			StoreDir:         storeDir,
			Port:             8080,
			SendAllowlist:    map[string]bool{},
			MaxDownloadBytes: 1 << 20,
		},
		store:  store,
		logger: waLog.Noop,
		token:  testToken,
	}
}

func (b *Bridge) testServer() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/send", b.guard(b.handleSend))
	mux.HandleFunc("/api/download", b.guard(b.handleDownload))
	mux.HandleFunc("/api/send_poll", b.guard(b.handleSendPoll))
	mux.HandleFunc("/api/create_group", b.guard(b.handleCreateGroup))
	mux.HandleFunc("/api/link_group", b.guard(b.handleLinkGroup))
	mux.HandleFunc("/api/update_group_participants", b.guard(b.handleUpdateParticipants))
	return mux
}

// post sends a well-formed, authorised request and lets the caller break it
func post(handler http.Handler, path, body string, mutate func(r *http.Request)) (int, APIResponse) {
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080"+path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+testToken)
	if mutate != nil {
		mutate(request)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	var response APIResponse
	json.Unmarshal(recorder.Body.Bytes(), &response)
	return recorder.Code, response
}

func TestGuardRejectsUntrustedCallers(t *testing.T) {
	bridge := newTestBridge(t)
	handler := bridge.testServer()
	body := `{"recipient":"27820000001","message":"hi"}`

	cases := []struct {
		name   string
		mutate func(r *http.Request)
		status int
	}{
		{"no token", func(r *http.Request) { r.Header.Del("Authorization") }, http.StatusUnauthorized},
		{"wrong token", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+strings.Repeat("f", 64)) }, http.StatusUnauthorized},
		{"token without bearer", func(r *http.Request) { r.Header.Set("Authorization", testToken) }, http.StatusUnauthorized},
		{"browser origin", func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }, http.StatusForbidden},
		{"browser form content type", func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, http.StatusUnsupportedMediaType},
		{"no content type", func(r *http.Request) { r.Header.Del("Content-Type") }, http.StatusUnsupportedMediaType},
		{"rebound host", func(r *http.Request) { r.Host = "evil.example:8080" }, http.StatusForbidden},
		{"other port", func(r *http.Request) { r.Host = "127.0.0.1:9999" }, http.StatusForbidden},
		{"get", func(r *http.Request) { r.Method = http.MethodGet }, http.StatusMethodNotAllowed},
	}

	for _, c := range cases {
		for _, path := range []string{"/api/send", "/api/download"} {
			status, response := post(handler, path, body, c.mutate)
			if status != c.status {
				t.Errorf("%s %s: status %d, want %d", c.name, path, status, c.status)
			}
			if response.Success || response.Message == "" {
				t.Errorf("%s %s: want a JSON refusal with a message, got %+v", c.name, path, response)
			}
		}
	}

	// localhost is the same machine and is accepted past the guard
	status, _ := post(handler, "/api/send", `{}`, func(r *http.Request) { r.Host = "localhost:8080" })
	if status != http.StatusBadRequest {
		t.Errorf("localhost host: status %d, want the request to reach validation (400)", status)
	}
}

func TestSendRules(t *testing.T) {
	known := "27820000001@s.whatsapp.net"
	group := "120363000000000001@g.us"

	cases := []struct {
		name      string
		configure func(cfg *Config)
		body      string
		status    int
		contains  string
	}{
		{"unknown number", nil, `{"recipient":"27829999999","message":"hi"}`, http.StatusForbidden, "not an existing chat"},
		{"unknown jid", nil, `{"recipient":"27829999999@s.whatsapp.net","message":"hi"}`, http.StatusForbidden, "not an existing chat"},
		{"no recipient", nil, `{"message":"hi"}`, http.StatusBadRequest, "Recipient is required"},
		{"empty message", nil, `{"recipient":"27820000001"}`, http.StatusBadRequest, "required"},
		{"bad recipient", nil, `{"recipient":"bob","message":"hi"}`, http.StatusBadRequest, "Invalid recipient"},
		{"media disabled", nil, `{"recipient":"27820000001","media_path":"/etc/passwd"}`, http.StatusForbidden, "Sending files is disabled"},
		{"read only", func(cfg *Config) { cfg.ReadOnly = true }, `{"recipient":"27820000001","message":"hi"}`, http.StatusForbidden, "read-only"},
		{"read only beats media", func(cfg *Config) { cfg.ReadOnly = true; cfg.EnableSendMedia = true }, `{"recipient":"27820000001","media_path":"/etc/passwd"}`, http.StatusForbidden, "read-only"},
		{"not on allowlist", func(cfg *Config) { cfg.SendAllowlist[group] = true }, `{"recipient":"27820000001","message":"hi"}`, http.StatusForbidden, "allowlist"},
		// Allowed requests get as far as the WhatsApp client, which is not connected in tests
		{"known number", nil, `{"recipient":"+27 82 000 0001","message":"hi"}`, http.StatusServiceUnavailable, "Not connected"},
		{"known jid", nil, `{"recipient":"` + known + `","message":"hi"}`, http.StatusServiceUnavailable, "Not connected"},
		{"known group", nil, `{"recipient":"` + group + `","message":"hi"}`, http.StatusServiceUnavailable, "Not connected"},
		{"on allowlist", func(cfg *Config) { cfg.SendAllowlist[known] = true }, `{"recipient":"27820000001","message":"hi"}`, http.StatusServiceUnavailable, "Not connected"},
		{"media enabled", func(cfg *Config) { cfg.EnableSendMedia = true }, `{"recipient":"27820000001","media_path":"/etc/passwd"}`, http.StatusServiceUnavailable, "Not connected"},
	}

	for _, c := range cases {
		bridge := newTestBridge(t)
		now := time.Now()
		bridge.store.StoreChat(known, "Alice", now)
		bridge.store.StoreChat(group, "Family", now)
		if c.configure != nil {
			c.configure(&bridge.cfg)
		}

		status, response := post(bridge.testServer(), "/api/send", c.body, nil)
		if status != c.status || !strings.Contains(response.Message, c.contains) || response.Success {
			t.Errorf("%s: got %d %q, want %d containing %q", c.name, status, response.Message, c.status, c.contains)
		}
	}
}

func TestMediaPathStaysInsideStore(t *testing.T) {
	bridge := newTestBridge(t)
	mediaRoot, _ := filepath.Abs(filepath.Join(bridge.cfg.StoreDir, "media"))

	hostile := []struct {
		messageID, chatJID, filename, mimeType string
	}{
		{"3EB0AAAA", "27820000001@s.whatsapp.net", "../../../../Library/LaunchAgents/evil.plist", ""},
		{"../../../evil", "../../..", "invoice.pdf", "application/pdf"},
		{"/etc/cron.d/evil", "/tmp", "x", ""},
		{"..", "..", "..", ""},
		{"", "", "", ""},
		{"3EB0BBBB", "27820000001@s.whatsapp.net", "a.sh\x00.pdf", ""},
		{"3EB0CCCC", "27820000001@s.whatsapp.net", "photo.jpg/../../x", "image/jpeg"},
	}

	for _, h := range hostile {
		path, err := bridge.mediaPath(h.messageID, h.chatJID, MediaInfo{Type: "document", Filename: h.filename, MimeType: h.mimeType})
		if err != nil {
			t.Errorf("mediaPath(%q, %q, %q): %v", h.messageID, h.chatJID, h.filename, err)
			continue
		}
		relative, err := filepath.Rel(mediaRoot, path)
		if err != nil || strings.HasPrefix(relative, "..") {
			t.Errorf("mediaPath(%q, %q, %q) = %q, outside %q", h.messageID, h.chatJID, h.filename, path, mediaRoot)
		}
		if strings.Count(relative, string(filepath.Separator)) != 1 {
			t.Errorf("mediaPath(%q, %q, %q) = %q, want exactly <chat>/<file> under the media root", h.messageID, h.chatJID, h.filename, relative)
		}
		if strings.Contains(filepath.Base(path), "evil.plist") {
			t.Errorf("mediaPath used the sender's file name: %q", path)
		}
	}
}

func TestMediaExtension(t *testing.T) {
	cases := []struct {
		media MediaInfo
		want  string
	}{
		{MediaInfo{Type: "image", MimeType: "image/png"}, ".png"},
		{MediaInfo{Type: "audio", MimeType: "audio/ogg; codecs=opus"}, ".ogg"},
		{MediaInfo{Type: "document", Filename: "Invoice 42.XLSX", MimeType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"}, ".xlsx"},
		{MediaInfo{Type: "document", Filename: "evil.plist/../x"}, ".bin"},
		{MediaInfo{Type: "document", Filename: "noextension"}, ".bin"},
		{MediaInfo{Type: "document", Filename: "a.b c"}, ".bin"},
		{MediaInfo{Type: "video"}, ".mp4"},
	}
	for _, c := range cases {
		if got := mediaExtension(c.media); got != c.want {
			t.Errorf("mediaExtension(%+v) = %q, want %q", c.media, got, c.want)
		}
	}
}

func TestDownloadRules(t *testing.T) {
	bridge := newTestBridge(t)
	handler := bridge.testServer()
	chat := "27820000001@s.whatsapp.net"
	now := time.Now()
	bridge.store.StoreChat(chat, "Alice", now)

	keys := MediaInfo{DirectPath: "/v/t62/x.enc", MediaKey: []byte{1}, FileSHA256: []byte{2}, FileEncSHA256: []byte{3}}
	store := func(id, content string, media MediaInfo) {
		t.Helper()
		err := bridge.store.StoreMessage(StoredMessage{ID: id, ChatJID: chat, Sender: "27820000001", Content: content, Timestamp: now, Media: media})
		if err != nil {
			t.Fatalf("StoreMessage: %v", err)
		}
	}

	text := MediaInfo{}
	store("TEXT", "hello", text)

	huge := keys
	huge.Type, huge.FileLength = "video", 5<<20
	store("HUGE", "", huge)

	hostile := keys
	hostile.Type, hostile.Filename, hostile.FileLength = "document", "../../../../evil.plist", 10
	store("HOSTILE", "", hostile)

	request := func(id string) (int, APIResponse) {
		return post(handler, "/api/download", `{"message_id":"`+id+`","chat_jid":"`+chat+`"}`, nil)
	}

	if status, response := request("MISSING"); status != http.StatusNotFound {
		t.Errorf("missing message: %d %q", status, response.Message)
	}
	if status, response := request("TEXT"); status != http.StatusBadRequest {
		t.Errorf("text message: %d %q", status, response.Message)
	}
	if status, response := request("HUGE"); status != http.StatusRequestEntityTooLarge || !strings.Contains(response.Message, "limit") {
		t.Errorf("oversized media: %d %q", status, response.Message)
	}
	if status, response := request("HOSTILE"); status != http.StatusServiceUnavailable {
		t.Errorf("download without a connection: %d %q", status, response.Message)
	}

	// Media that is already on disk is served from the path built from the message ID
	path, err := bridge.mediaPath("HOSTILE", chat, hostile)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Dir(path), 0700)
	os.WriteFile(path, []byte("0123456789"), 0600)

	status, response := request("HOSTILE")
	if status != http.StatusOK || !response.Success || response.Path != path {
		t.Fatalf("cached media: %d %+v, want path %q", status, response, path)
	}
	if response.Filename != hostile.Filename {
		t.Errorf("display name = %q, want the sender's name %q", response.Filename, hostile.Filename)
	}
	mediaRoot, _ := filepath.Abs(filepath.Join(bridge.cfg.StoreDir, "media"))
	if !strings.HasPrefix(response.Path, mediaRoot+string(filepath.Separator)) {
		t.Errorf("path %q is outside %q", response.Path, mediaRoot)
	}
}

func TestStorePermissionsAndToken(t *testing.T) {
	bridge := newTestBridge(t)
	storeDir := bridge.cfg.StoreDir

	token, err := loadOrCreateToken(storeDir)
	if err != nil || len(token) != 64 {
		t.Fatalf("loadOrCreateToken = %q, %v", token, err)
	}
	again, _ := loadOrCreateToken(storeDir)
	if again != token {
		t.Errorf("token changed between starts")
	}

	restrictFiles(storeDir)
	if info, _ := os.Stat(storeDir); info.Mode().Perm() != 0700 {
		t.Errorf("store directory mode %o, want 700", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(storeDir)
	for _, entry := range entries {
		info, _ := entry.Info()
		if info.Mode().IsRegular() && info.Mode().Perm() != 0600 {
			t.Errorf("%s mode %o, want 600", entry.Name(), info.Mode().Perm())
		}
	}
}

func TestStoreChatAndTimestamps(t *testing.T) {
	bridge := newTestBridge(t)
	store := bridge.store
	chat := "27820000001@s.whatsapp.net"
	johannesburg := time.FixedZone("SAST", 2*3600)
	newer := time.Date(2026, 10, 10, 17, 4, 5, 0, johannesburg)
	older := newer.Add(-48 * time.Hour)

	store.StoreChat(chat, "27820000001", newer)
	store.StoreChat(chat, "ignored", older) // history arriving after live messages must not move the chat back

	var name, last string
	store.db.QueryRow("SELECT name, CAST(last_message_time AS TEXT) FROM chats WHERE jid = ?", chat).Scan(&name, &last)
	if last != "2026-10-10 15:04:05+00:00" {
		t.Errorf("last_message_time = %q, want UTC 2026-10-10 15:04:05+00:00", last)
	}
	if name != "27820000001" {
		t.Errorf("name = %q, want it unchanged by a later StoreChat", name)
	}

	store.SetChatName(chat, "Alice")
	store.SetChatName(chat, "") // an unknown name never erases a known one
	if name, _ := store.ChatName(chat); name != "Alice" {
		t.Errorf("name = %q, want Alice", name)
	}
	store.SetChatName("nobody@s.whatsapp.net", "Ghost")
	if _, exists := store.ChatName("nobody@s.whatsapp.net"); exists {
		t.Errorf("SetChatName created a chat")
	}

	store.StoreMessage(StoredMessage{ID: "A", ChatJID: chat, Sender: "27820000001", Content: "first", Timestamp: newer})
	store.UpdateMessageContent("A", chat, "27820000001", false, "edited")
	var content, timestamp string
	store.db.QueryRow("SELECT content, CAST(timestamp AS TEXT) FROM messages WHERE id = 'A'").Scan(&content, &timestamp)
	if content != "edited" || timestamp != "2026-10-10 15:04:05+00:00" {
		t.Errorf("message = %q at %q", content, timestamp)
	}
	store.DeleteMessage("A", chat, "27820000001", false)
	var count int
	store.db.QueryRow("SELECT COUNT(*) FROM messages").Scan(&count)
	if count != 0 {
		t.Errorf("deleted message still stored")
	}
}

func TestMergeChat(t *testing.T) {
	bridge := newTestBridge(t)
	store := bridge.store
	hidden := "111222333444555@lid"
	phone := "27820000001@s.whatsapp.net"
	early := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	late := time.Date(2026, 10, 9, 8, 0, 0, 0, time.UTC)

	store.StoreChat(phone, "Alice", early)
	store.StoreMessage(StoredMessage{ID: "SHARED", ChatJID: phone, Sender: "27820000001", Content: "kept", Timestamp: early})
	store.StoreChat(hidden, "111222333444555", late)
	store.StoreMessage(StoredMessage{ID: "SHARED", ChatJID: hidden, Sender: hidden, Content: "duplicate", Timestamp: early})
	store.StoreMessage(StoredMessage{ID: "NEW", ChatJID: hidden, Sender: hidden, Content: "moved", Timestamp: late})

	if err := store.MergeChat(hidden, phone, "27820000001"); err != nil {
		t.Fatalf("MergeChat: %v", err)
	}
	store.RenameSender(hidden, "27820000001")

	if chats, _ := store.HiddenChats(); len(chats) != 0 {
		t.Errorf("hidden chat still present: %v", chats)
	}
	if senders, _ := store.HiddenSenders(); len(senders) != 0 {
		t.Errorf("hidden senders still present: %v", senders)
	}

	var count int
	var last string
	store.db.QueryRow("SELECT COUNT(*) FROM messages WHERE chat_jid = ?", phone).Scan(&count)
	store.db.QueryRow("SELECT CAST(last_message_time AS TEXT) FROM chats WHERE jid = ?", phone).Scan(&last)
	if count != 2 || last != formatTimestamp(late) {
		t.Errorf("merged chat has %d messages, last %q; want 2 and %q", count, last, formatTimestamp(late))
	}
	if name, _ := store.ChatName(phone); name != "Alice" {
		t.Errorf("merge changed the name to %q", name)
	}

	// Merging into a chat that does not exist yet creates it
	other := "999888777666555@lid"
	store.StoreChat(other, "999888777666555", late)
	store.StoreMessage(StoredMessage{ID: "ONLY", ChatJID: other, Sender: other, Content: "hello", Timestamp: late})
	if err := store.MergeChat(other, "27820000002@s.whatsapp.net", "27820000002"); err != nil {
		t.Fatalf("MergeChat into new chat: %v", err)
	}
	if name, exists := store.ChatName("27820000002@s.whatsapp.net"); !exists || name != "27820000002" {
		t.Errorf("new chat = %q, %v", name, exists)
	}
}

func TestNormalizeRecipient(t *testing.T) {
	valid := map[string]string{
		"27820000001":                   "27820000001@s.whatsapp.net",
		"+27 82 000-0001":               "27820000001@s.whatsapp.net",
		"27820000001@s.whatsapp.net":    "27820000001@s.whatsapp.net",
		"27820000001:12@s.whatsapp.net": "27820000001@s.whatsapp.net",
		"120363000000000001@g.us":       "120363000000000001@g.us",
	}
	for input, want := range valid {
		jid, err := normalizeRecipient(input)
		if err != nil || jid.String() != want {
			t.Errorf("normalizeRecipient(%q) = %q, %v; want %q", input, jid.String(), err, want)
		}
	}
	for _, input := range []string{"", "bob", "123", "2782000000a", "@g.us", "../../x"} {
		if jid, err := normalizeRecipient(input); err == nil {
			t.Errorf("normalizeRecipient(%q) = %q, want an error", input, jid.String())
		}
	}
}

func TestAnalyzeOggOpus(t *testing.T) {
	// Garbage and truncated input must be refused or survived, never panic
	for _, data := range [][]byte{nil, []byte("Ogg"), []byte("OggS"), append([]byte("OggS"), make([]byte, 40)...), append([]byte("OggS"), 0xff)} {
		analyzeOggOpus(data)
	}
	truncated := append([]byte("OggS"), make([]byte, 23)...)
	truncated[26] = 1
	truncated = append(truncated, 200, 'O', 'p', 'u', 's', 'H', 'e', 'a', 'd')
	analyzeOggOpus(truncated)
}

func TestServerListensOnLoopbackOnly(t *testing.T) {
	bridge := newTestBridge(t)

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	bridge.cfg.Port = probe.Addr().(*net.TCPAddr).Port
	probe.Close()

	if err := bridge.startRESTServer(); err != nil {
		t.Fatalf("startRESTServer: %v", err)
	}

	// A real request over the loopback interface gets through the guard
	url := fmt.Sprintf("http://127.0.0.1:%d/api/send", bridge.cfg.Port)
	request, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+testToken)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("loopback request failed: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Errorf("loopback request: status %d, want 400", response.StatusCode)
	}

	// The same port is closed on every other address of this machine
	addresses, _ := net.InterfaceAddrs()
	checked := 0
	for _, address := range addresses {
		ipNet, ok := address.(*net.IPNet)
		if !ok || ipNet.IP.IsLoopback() || ipNet.IP.To4() == nil {
			continue
		}
		checked++
		target := net.JoinHostPort(ipNet.IP.String(), fmt.Sprint(bridge.cfg.Port))
		if conn, err := net.DialTimeout("tcp", target, time.Second); err == nil {
			conn.Close()
			t.Errorf("API is reachable on %s", target)
		}
	}
	t.Logf("checked %d non-loopback addresses", checked)
}

func TestLegacyTimestampsAreMigrated(t *testing.T) {
	bridge := newTestBridge(t)
	storeDir := bridge.cfg.StoreDir
	chat := "27820000001@s.whatsapp.net"

	// Rows as the earlier version wrote them: local time with its offset
	bridge.store.db.Exec("INSERT INTO chats (jid, name, last_message_time) VALUES (?, 'Alice', '2026-10-09 09:30:00+02:00')", chat)
	bridge.store.db.Exec("INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES ('OLD', ?, '27820000001', 'old', '2026-10-09 09:30:00+02:00', 0)", chat)
	bridge.store.db.Exec("INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES ('NEW', ?, '27820000001', 'new', '2026-10-09 08:00:00+00:00', 0)", chat)
	bridge.store.Close()

	reopened, err := NewMessageStore(storeDir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()

	var old, current, last string
	reopened.db.QueryRow("SELECT CAST(timestamp AS TEXT) FROM messages WHERE id = 'OLD'").Scan(&old)
	reopened.db.QueryRow("SELECT CAST(timestamp AS TEXT) FROM messages WHERE id = 'NEW'").Scan(&current)
	reopened.db.QueryRow("SELECT CAST(last_message_time AS TEXT) FROM chats WHERE jid = ?", chat).Scan(&last)
	if old != "2026-10-09 07:30:00+00:00" || last != "2026-10-09 07:30:00+00:00" || current != "2026-10-09 08:00:00+00:00" {
		t.Errorf("after migration: old %q, chat %q, current %q", old, last, current)
	}
}

func TestHugeDeclaredLengthIsStored(t *testing.T) {
	bridge := newTestBridge(t)
	chat := "27820000001@s.whatsapp.net"
	bridge.store.StoreChat(chat, "Alice", time.Now())
	err := bridge.store.StoreMessage(StoredMessage{ID: "BIG", ChatJID: chat, Sender: "27820000001", Content: "caption", Timestamp: time.Now(),
		Media: MediaInfo{Type: "document", FileLength: 1 << 63}})
	if err != nil {
		t.Fatalf("StoreMessage: %v", err)
	}
	if media, err := bridge.store.GetMediaInfo("BIG", chat); err != nil || media.FileLength == 0 {
		t.Errorf("GetMediaInfo = %+v, %v", media, err)
	}
	if status, _ := post(bridge.testServer(), "/api/download", `{"message_id":"BIG","chat_jid":"`+chat+`"}`, nil); status != http.StatusRequestEntityTooLarge {
		t.Errorf("download of a huge declared length: status %d, want 413", status)
	}
}

func TestCappedFile(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "capped")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	capped := &cappedFile{file: file, limit: 10}

	// io.Copy must not find a way around Write
	if _, ok := interface{}(capped).(io.ReaderFrom); ok {
		t.Fatalf("cappedFile exposes ReadFrom, which bypasses the limit")
	}
	if _, err := io.Copy(capped, strings.NewReader("0123456789")); err != nil || capped.exceeded {
		t.Fatalf("write up to the limit: %v", err)
	}
	if _, err := io.Copy(capped, strings.NewReader("x")); err == nil || !capped.exceeded {
		t.Errorf("write past the limit was accepted")
	}
	if _, err := capped.WriteAt([]byte("xx"), 9); err == nil {
		t.Errorf("WriteAt past the limit was accepted")
	}
	if err := capped.Truncate(11); err == nil {
		t.Errorf("Truncate past the limit was accepted")
	}
	if info, _ := file.Stat(); info.Size() != 10 {
		t.Errorf("file grew to %d bytes", info.Size())
	}
}

func TestStoreFilesCannotBeSent(t *testing.T) {
	bridge := newTestBridge(t)
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "photo.jpg"), []byte("x"), 0600)
	os.Symlink(filepath.Join(bridge.cfg.StoreDir, "messages.db"), filepath.Join(outside, "holiday.jpg"))
	os.Symlink(bridge.cfg.StoreDir, filepath.Join(outside, "album"))

	inside := []string{
		filepath.Join(bridge.cfg.StoreDir, "whatsapp.db"),
		filepath.Join(bridge.cfg.StoreDir, "api_token"),
		filepath.Join(bridge.cfg.StoreDir, "media", "x", "y.jpg"),
		filepath.Join(bridge.cfg.StoreDir, "..", "store", "api_token"),
		filepath.Join(outside, "holiday.jpg"),
		filepath.Join(outside, "album", "api_token"),
		bridge.cfg.StoreDir,
	}
	for _, path := range inside {
		if !bridge.insideStore(path) {
			t.Errorf("insideStore(%q) = false", path)
		}
	}
	for _, path := range []string{filepath.Join(outside, "photo.jpg"), bridge.cfg.StoreDir + "-other/file", "/etc/hosts"} {
		if bridge.insideStore(path) {
			t.Errorf("insideStore(%q) = true", path)
		}
	}
}
