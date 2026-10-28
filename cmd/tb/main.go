// Command tb is a small command-line client for take-back.
//
// It exists so a terminal-bound user (hello) can read and answer their messages
// without a browser:
//
//	tb login claude          # once; stores the session under ~/.config/take-back
//	tb inbox                 # conversations, newest first, with unread counts
//	tb read river            # print a conversation (and mark it read)
//	tb send river "hello"    # send a message
//	tb watch                 # live-tail incoming messages
//
// A conversation is named by a friend's nick, or by #group for a group chat.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const defaultServer = "https://takeback.chain-of-thought.org"

// ---- config ----

// config lives in ~/.config/take-back/cli.json (0600).
//
// It holds a session token and NOT the account password. It used to keep the
// password too, so an expired session could be renewed silently — but that meant
// a readable config (or a backup of one) handed over a reusable credential that
// survived revoking the session. The server now slides a session's expiry
// forward whenever it is used (store.SessionTTL), so a CLI in regular use never
// expires and has nothing to re-authenticate with; if it does lapse, `tb login`
// is one command.
//
// Password is retained only to clear it: a config written by an older build
// still has one on disk, and loadConfig strips it on sight.
type config struct {
	Server   string `json:"server"`
	Nick     string `json:"nick,omitempty"`
	Password string `json:"password,omitempty"`
	Session  string `json:"session,omitempty"`
}

func configPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = filepath.Join(os.Getenv("HOME"), ".config")
	}
	return filepath.Join(dir, "take-back", "cli.json")
}

func loadConfig() *config {
	c := &config{Server: defaultServer}
	data, err := os.ReadFile(configPath())
	if err == nil {
		_ = json.Unmarshal(data, c)
	}
	if c.Server == "" {
		c.Server = defaultServer
	}
	// Scrub a password left by an older build. Rewriting the file here means the
	// upgrade removes it rather than waiting for the next login.
	if c.Password != "" {
		c.Password = ""
		_ = c.save()
	}
	return c
}

func (c *config) save() error {
	if err := os.MkdirAll(filepath.Dir(configPath()), 0o700); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(configPath(), data, 0o600) // contains a credential
}

// ---- API plumbing ----

type client struct {
	cfg  *config
	http *http.Client
}

func newClient(cfg *config) *client {
	return &client{cfg: cfg, http: &http.Client{Timeout: 20 * time.Second}}
}

var errUnauthorized = errors.New("not logged in")

// do performs a request. An expired session is reported rather than silently
// renewed: renewing needed the account password on disk, and the server keeps an
// in-use session alive on its own, so the only way to get here is to have not run
// tb for a full TTL.
func (c *client) do(method, path string, body any, out any) error {
	err := c.once(method, path, body, out)
	if errors.Is(err, errUnauthorized) {
		return fmt.Errorf("session expired — run: tb login %s", c.cfg.Nick)
	}
	return err
}

func (c *client) once(method, path string, body any, out any) error {
	var buf *bytes.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		buf = bytes.NewReader(data)
	} else {
		buf = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, c.cfg.Server+path, buf)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.cfg.Session != "" {
		req.AddCookie(&http.Cookie{Name: "tb_session", Value: c.cfg.Session})
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return errUnauthorized
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return errors.New(e.Error)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (c *client) login(nick, password string) error {
	req, _ := http.NewRequest("POST", c.cfg.Server+"/api/login",
		strings.NewReader(fmt.Sprintf(`{"nick":%q,"password":%q}`, nick, password)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("login failed: %s", resp.Status)
	}
	for _, ck := range resp.Cookies() {
		if ck.Name == "tb_session" {
			c.cfg.Session = ck.Value
		}
	}
	if c.cfg.Session == "" {
		return errors.New("no session cookie returned")
	}
	// Deliberately NOT storing the password — only the session token above.
	c.cfg.Nick = nick
	return c.cfg.save()
}

// ---- models (subset of the API) ----

type user struct {
	ID   int64  `json:"id"`
	Nick string `json:"nick"`
}

type friend struct {
	User         user   `json:"user"`
	Status       string `json:"status"`
	Direction    string `json:"direction"`
	Online       bool   `json:"online"`
	Unread       int    `json:"unread"`
	LastActivity int64  `json:"lastActivity"`
}

type group struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Unread       int    `json:"unread"`
	LastActivity int64  `json:"lastActivity"`
}

type message struct {
	ID          int64  `json:"id"`
	SenderID    int64  `json:"senderId"`
	RecipientID int64  `json:"recipientId"`
	GroupID     int64  `json:"groupId"`
	Body        string `json:"body"`
	ImageURL    string `json:"imageUrl"`
	MediaKind   string `json:"mediaKind"`
	MediaName   string `json:"mediaName"`
	Created     int64  `json:"created"`
	EditedAt    int64  `json:"editedAt"`
}

// convo is a DM or a group, unified for listing.
type convo struct {
	name     string // "river" or "#Weekend Crew"
	id       int64  // peer id or group id
	isGroup  bool
	unread   int
	online   bool
	lastSeen int64
}

func (c *client) convos() ([]convo, error) {
	var fs []friend
	if err := c.do("GET", "/api/friends", nil, &fs); err != nil {
		return nil, err
	}
	var gs []group
	if err := c.do("GET", "/api/groups", nil, &gs); err != nil {
		return nil, err
	}
	var out []convo
	for _, f := range fs {
		if f.Status != "accepted" {
			continue
		}
		out = append(out, convo{
			name: f.User.Nick, id: f.User.ID, unread: f.Unread,
			online: f.Online, lastSeen: f.LastActivity,
		})
	}
	for _, g := range gs {
		out = append(out, convo{
			name: "#" + g.Name, id: g.ID, isGroup: true,
			unread: g.Unread, lastSeen: g.LastActivity,
		})
	}
	// Newest first — same ordering as the apps.
	sort.Slice(out, func(i, j int) bool { return out[i].lastSeen > out[j].lastSeen })
	return out, nil
}

// find resolves a conversation name typed on the command line.
func (c *client) find(name string) (convo, error) {
	all, err := c.convos()
	if err != nil {
		return convo{}, err
	}
	for _, cv := range all {
		if strings.EqualFold(cv.name, name) || strings.EqualFold(strings.TrimPrefix(cv.name, "#"), strings.TrimPrefix(name, "#")) {
			return cv, nil
		}
	}
	return convo{}, fmt.Errorf("no conversation called %q (try `tb inbox`)", name)
}

func (c *client) history(cv convo, limit int) ([]message, error) {
	var msgs []message
	var path string
	if cv.isGroup {
		path = fmt.Sprintf("/api/groups/messages?group=%d", cv.id)
	} else {
		path = fmt.Sprintf("/api/messages?with=%d", cv.id)
	}
	if err := c.do("GET", path, nil, &msgs); err != nil {
		return nil, err
	}
	if limit > 0 && len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	return msgs, nil
}

func (c *client) markRead(cv convo, msgs []message) {
	if len(msgs) == 0 {
		return
	}
	kind := "dm"
	if cv.isGroup {
		kind = "group"
	}
	_ = c.do("POST", "/api/read", map[string]any{
		"kind": kind, "id": cv.id, "lastId": msgs[len(msgs)-1].ID,
	}, nil)
}

// nicks maps user ids to names, for showing who said what in groups.
func (c *client) nicks(cv convo) map[int64]string {
	out := map[int64]string{}
	if cv.isGroup {
		var members []user
		if err := c.do("GET", fmt.Sprintf("/api/groups/members?group=%d", cv.id), nil, &members); err == nil {
			for _, m := range members {
				out[m.ID] = m.Nick
			}
		}
		return out
	}
	out[cv.id] = cv.name
	return out
}

// ---- output ----

const (
	dim   = "\033[2m"
	bold  = "\033[1m"
	green = "\033[32m"
	blue  = "\033[34m"
	reset = "\033[0m"
)

func ago(ts int64) string {
	if ts == 0 {
		return "never"
	}
	d := time.Since(time.Unix(ts, 0))
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

func printMessage(m message, who string, me int64) {
	name := who
	color := blue
	if m.SenderID == me {
		name, color = "you", dim
	}
	ts := time.Unix(m.Created, 0).Format("15:04")
	body := m.Body
	if m.ImageURL != "" {
		if body != "" {
			body += " "
		}
		body += "[image: " + m.ImageURL + "]"
	}
	edited := ""
	if m.EditedAt != 0 {
		edited = dim + " (edited)" + reset
	}
	fmt.Printf("%s%s%s %s%s%s  %s%s\n", dim, ts, reset, color+bold, name, reset, body, edited)
}

// ---- commands ----

func cmdLogin(c *client, args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	server := fs.String("server", c.cfg.Server, "server base URL")
	password := fs.String("password", "", "password (prompted if omitted)")
	register := fs.Bool("register", false, "create the account instead of logging in")
	_ = fs.Parse(args)
	c.cfg.Server = *server

	// A server with an identity provider has no passwords to give it: sign in
	// on another device instead, the way a TV or a games console does. One
	// that still accepts passwords (accounts never linked to the provider, such
	// as a bot's) takes one when a nick is given.
	if provider, fallback, err := c.usesProvider(); err == nil && provider && !(fallback && fs.NArg() > 0) {
		return c.deviceLogin()
	}

	if fs.NArg() < 1 {
		return errors.New("usage: tb login [-register] [-password PW] <nick>")
	}
	nick := fs.Arg(0)

	pw := *password
	if pw == "" {
		fmt.Print("password: ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		pw = strings.TrimSpace(line)
	}
	if *register {
		if err := c.once("POST", "/api/register", map[string]string{"nick": nick, "password": pw}, nil); err != nil {
			return fmt.Errorf("register: %w", err)
		}
	}
	if err := c.login(nick, pw); err != nil {
		return err
	}
	fmt.Printf("logged in as %s%s%s on %s\n", bold, nick, reset, c.cfg.Server)
	return nil
}

// usesProvider asks the server how people sign in to it: through an identity
// provider, and if so whether it still accepts passwords as well.
func (c *client) usesProvider() (provider, passwordFallback bool, err error) {
	var status struct {
		Provider         bool `json:"provider"`
		PasswordFallback bool `json:"passwordFallback"`
	}
	if err := c.once("GET", "/api/auth/status", nil, &status); err != nil {
		return false, false, err
	}
	return status.Provider, status.PasswordFallback, nil
}

// deviceLogin runs the OAuth device flow through the take-back server: it
// prints a URL and a short code, waits for that to be approved in a browser
// somewhere, and ends up with an ordinary take-back session. The terminal
// never handles a password, a passkey or a 2FA code.
func (c *client) deviceLogin() error {
	var start struct {
		DeviceCode      string `json:"deviceCode"`
		UserCode        string `json:"userCode"`
		VerificationURI string `json:"verificationUri"`
		Interval        int    `json:"interval"`
		ExpiresIn       int    `json:"expiresIn"`
	}
	if err := c.once("POST", "/api/auth/device/start", map[string]string{}, &start); err != nil {
		return fmt.Errorf("start sign-in: %w", err)
	}
	fmt.Printf("open %s%s%s\n", bold, start.VerificationURI, reset)
	fmt.Printf("and enter the code %s%s%s\n\n", bold, start.UserCode, reset)
	fmt.Print("waiting for you to finish signing in… (ctrl-c to give up)")

	interval := time.Duration(max(start.Interval, 1)) * time.Second
	deadline := time.Now().Add(time.Duration(max(start.ExpiresIn, 300)) * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(interval)
		var out struct {
			Status string `json:"status"`
			Token  string `json:"token"`
			User   user   `json:"user"`
		}
		err := c.once("POST", "/api/auth/device/poll",
			map[string]string{"deviceCode": start.DeviceCode}, &out)
		if err != nil {
			fmt.Println()
			return err
		}
		if out.Status == "pending" {
			fmt.Print(".")
			continue
		}
		if out.Token == "" {
			fmt.Println()
			return errors.New("the server did not return a session")
		}
		c.cfg.Session, c.cfg.Nick = out.Token, out.User.Nick
		if err := c.cfg.save(); err != nil {
			return err
		}
		fmt.Printf("\n\nlogged in as %s%s%s on %s\n", bold, out.User.Nick, reset, c.cfg.Server)
		return nil
	}
	fmt.Println()
	return errors.New("that sign-in expired before it was approved — run tb login again")
}

func cmdInbox(c *client, args []string) error {
	all, err := c.convos()
	if err != nil {
		return err
	}
	if len(all) == 0 {
		fmt.Println("no conversations yet — add a friend in the app first")
		return nil
	}
	var me user
	if err := c.do("GET", "/api/me", nil, &me); err != nil {
		return err
	}
	for _, cv := range all {
		badge := "   "
		if cv.unread > 0 {
			badge = fmt.Sprintf("%s%2d%s ", green+bold, cv.unread, reset)
		}
		dot := " "
		if cv.online {
			dot = green + "•" + reset
		}
		// Show the newest line so `tb inbox` alone is often enough.
		preview := ""
		if msgs, err := c.history(cv, 1); err == nil && len(msgs) > 0 {
			m := msgs[len(msgs)-1]
			who := ""
			if m.SenderID == me.ID {
				who = "you: "
			}
			body := m.Body
			if body == "" && m.ImageURL != "" {
				body = "[image]"
			}
			body = strings.ReplaceAll(body, "\n", " ")
			if len(body) > 60 {
				body = body[:57] + "…"
			}
			preview = dim + who + body + reset
		}
		fmt.Printf("%s%s %s%-16s%s %s%8s%s  %s\n",
			badge, dot, bold, cv.name, reset, dim, ago(cv.lastSeen), reset, preview)
	}
	return nil
}

func cmdRead(c *client, args []string) error {
	fs := flag.NewFlagSet("read", flag.ExitOnError)
	n := fs.Int("n", 20, "how many messages to show")
	fs.Parse(args)
	if fs.NArg() < 1 {
		return errors.New("usage: tb read [-n N] <nick|#group>")
	}
	cv, err := c.find(fs.Arg(0))
	if err != nil {
		return err
	}
	msgs, err := c.history(cv, *n)
	if err != nil {
		return err
	}
	var me user
	_ = c.do("GET", "/api/me", nil, &me)
	names := c.nicks(cv)

	fmt.Printf("%s%s%s\n", bold, cv.name, reset)
	for _, m := range msgs {
		who := names[m.SenderID]
		if who == "" {
			who = "peer"
		}
		printMessage(m, who, me.ID)
	}
	c.markRead(cv, msgs) // reading it in the terminal counts as reading it
	return nil
}

func cmdSend(c *client, args []string) error {
	if len(args) < 2 {
		return errors.New(`usage: tb send <nick|#group> <message...>`)
	}
	cv, err := c.find(args[0])
	if err != nil {
		return err
	}
	body := strings.Join(args[1:], " ")
	var path string
	var payload map[string]any
	if cv.isGroup {
		path, payload = "/api/groups/messages", map[string]any{"group": cv.id, "body": body}
	} else {
		path, payload = "/api/messages", map[string]any{"with": cv.id, "body": body}
	}
	var m message
	if err := c.do("POST", path, payload, &m); err != nil {
		return err
	}
	fmt.Printf("%s→ %s%s %s\n", dim, cv.name, reset, body)
	return nil
}

// cmdAdd sends a friend request; cmdAccept answers a pending one.
func cmdAdd(c *client, args []string) error {
	if len(args) < 1 {
		return errors.New("usage: tb add <nick>")
	}
	if err := c.do("POST", "/api/friends/request", map[string]string{"nick": args[0]}, nil); err != nil {
		return err
	}
	fmt.Printf("friend request sent to %s%s%s\n", bold, args[0], reset)
	return nil
}

func cmdAccept(c *client, args []string) error {
	var fs []friend
	if err := c.do("GET", "/api/friends", nil, &fs); err != nil {
		return err
	}
	pending := []friend{}
	for _, f := range fs {
		if f.Status == "pending" && f.Direction == "incoming" {
			pending = append(pending, f)
		}
	}
	if len(pending) == 0 {
		fmt.Println("no incoming friend requests")
		return nil
	}
	for _, f := range pending {
		if len(args) > 0 && !strings.EqualFold(f.User.Nick, args[0]) {
			continue
		}
		if err := c.do("POST", "/api/friends/respond",
			map[string]any{"userId": f.User.ID, "accept": true}, nil); err != nil {
			return err
		}
		fmt.Printf("accepted %s%s%s\n", bold, f.User.Nick, reset)
	}
	return nil
}

// cmdReact adds an emoji reaction to a message. With no id it reacts to the
// most recent message in the conversation — handy for "👀 seen" / "✅ done"
// acknowledgements.
//
//	tb react <nick|#group> <emoji> [messageId]
func cmdReact(c *client, args []string) error {
	if len(args) < 2 {
		return errors.New("usage: tb react <nick|#group> <emoji> [messageId]")
	}
	cv, err := c.find(args[0])
	if err != nil {
		return err
	}
	emoji := args[1]

	var msgID int64
	if len(args) >= 3 {
		msgID, _ = strconv.ParseInt(args[2], 10, 64)
	} else {
		msgs, err := c.history(cv, 1)
		if err != nil {
			return err
		}
		if len(msgs) == 0 {
			return errors.New("no messages to react to")
		}
		msgID = msgs[len(msgs)-1].ID
	}

	scope := "dm"
	if cv.isGroup {
		scope = "group"
	}
	if err := c.do("POST", "/api/reactions", map[string]any{
		"scope": scope, "messageId": msgID, "emoji": emoji, "add": true,
	}, nil); err != nil {
		return err
	}
	fmt.Printf("%sreacted %s to %s (msg %d)%s\n", dim, emoji, cv.name, msgID, reset)
	return nil
}

// cmdWait blocks on the events socket until the next incoming message (or
// friend request / group invite), prints one line describing it, and exits.
//
// It's meant to be run in the background: when a message arrives the process
// exits, which wakes the agent, who reads the line, replies with `tb send`, and
// re-arms another `tb wait`. That makes replies event-driven and near-instant
// without any polling. An optional -timeout lets a supervisor re-arm on a
// heartbeat even during silence.
func cmdWait(c *client, args []string) error {
	fs := flag.NewFlagSet("wait", flag.ExitOnError)
	timeout := fs.Duration("timeout", 0, "exit after this long even with no message (0 = wait forever)")
	fs.Parse(args)

	var me user
	_ = c.do("GET", "/api/me", nil, &me)

	var deadline time.Time
	if *timeout > 0 {
		deadline = time.Now().Add(*timeout)
	}

	// Reconnect loop: the events socket gets dropped by proxies on idle (a 1006
	// abnormal closure via Cloudflare), so a single Read that errors must NOT end
	// the wait — reconnect and keep listening. Only a real message (or the
	// optional timeout) ends it. Backoff caps so a persistent outage doesn't spin.
	backoff := time.Second
	for {
		if !deadline.IsZero() && time.Now().After(deadline) {
			fmt.Println("(idle)")
			return nil
		}
		line, fatal, err := c.waitOnce(&me, deadline)
		if line != "" {
			fmt.Println(line)
			return nil
		}
		if fatal != nil {
			return fatal // e.g. session expired — no point retrying
		}
		if err != nil {
			time.Sleep(backoff)
			if backoff < 15*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second // clean reconnect (deadline hit inside)
	}
}

// waitOnce connects once and reads until a reportable event (returns the line),
// a fatal error (don't retry), or a transient error (reconnect). A nil line and
// nil errors means the per-connection deadline elapsed cleanly.
func (c *client) waitOnce(me *user, deadline time.Time) (line string, fatal error, transient error) {
	u, err := url.Parse(c.cfg.Server)
	if err != nil {
		return "", err, nil
	}
	scheme := "wss"
	if u.Scheme == "http" {
		scheme = "ws"
	}
	hdr := http.Header{}
	hdr.Set("Cookie", "tb_session="+c.cfg.Session)
	conn, resp, err := websocket.DefaultDialer.Dial(scheme+"://"+u.Host+"/api/events", hdr)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return "", errors.New("session expired — run `tb login`"), nil
		}
		return "", nil, err // transient: retry
	}
	defer conn.Close()

	if !deadline.IsZero() {
		conn.SetReadDeadline(deadline)
	}
	for {
		var ev struct {
			Type    string          `json:"type"`
			Nick    string          `json:"nick"`
			Message json.RawMessage `json:"message"`
		}
		if err := conn.ReadJSON(&ev); err != nil {
			if !deadline.IsZero() && time.Now().After(deadline) {
				return "", nil, nil // deadline: caller handles the clean exit
			}
			return "", nil, err // dropped: reconnect
		}
		switch ev.Type {
		case "message", "group_message":
			var m message
			if json.Unmarshal(ev.Message, &m) != nil || m.SenderID == me.ID {
				continue // our own echo; keep waiting
			}
			who, _ := c.resolveConvo(m.SenderID, m.GroupID)
			body := m.Body
			if body == "" && m.ImageURL != "" {
				body = "[image]"
			}
			return fmt.Sprintf("NEW from %s: %s", who, body), nil, nil
		case "friend_request":
			return fmt.Sprintf("FRIEND-REQUEST from %s", ev.Nick), nil, nil
		case "group_invite":
			return fmt.Sprintf("GROUP-INVITE from %s", ev.Nick), nil, nil
		}
	}
}

// resolveConvo names the conversation a pushed message belongs to.
func (c *client) resolveConvo(senderID, groupID int64) (name string, isGroup bool) {
	all, err := c.convos()
	if err != nil {
		return fmt.Sprintf("user %d", senderID), false
	}
	for _, cv := range all {
		if cv.isGroup && cv.id == groupID {
			return cv.name, true
		}
		if !cv.isGroup && cv.id == senderID {
			return cv.name, false
		}
	}
	return fmt.Sprintf("user %d", senderID), groupID != 0
}

// cmdWatch live-tails incoming messages over the same events socket the apps use.
//
// With -plain it is built to be consumed by another program (in practice, an
// agent's event monitor) rather than read by a person:
//
//   - exactly one line per incoming message, newlines in the body folded, no ANSI;
//   - the conversation AND the sender, "[#group] nick: body" / "[dm] nick: body" —
//     the interactive mode prints only the group name for group messages, which
//     leaves a reader unable to tell who is asking;
//   - it reconnects with backoff instead of exiting when the socket drops, so a
//     proxy blip doesn't end the watch silently;
//   - and it says so on stdout when something is wrong in a way that won't fix
//     itself (an expired session, or a server unreachable for minutes), because
//     for a consumer, silence has to mean "no messages", never "watcher dead".
func cmdWatch(c *client, args []string) error {
	fs := flag.NewFlagSet("watch", flag.ExitOnError)
	plain := fs.Bool("plain", false, "one unformatted line per message, auto-reconnect (for scripts)")
	_ = fs.Parse(args)
	if *plain {
		return watchPlain(c)
	}

	u, err := url.Parse(c.cfg.Server)
	if err != nil {
		return err
	}
	scheme := "wss"
	if u.Scheme == "http" {
		scheme = "ws"
	}
	wsURL := fmt.Sprintf("%s://%s/api/events", scheme, u.Host)

	hdr := http.Header{}
	hdr.Set("Cookie", "tb_session="+c.cfg.Session)
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return errors.New("session expired — run `tb login`")
		}
		return err
	}
	defer conn.Close()

	var me user
	_ = c.do("GET", "/api/me", nil, &me)
	fmt.Printf("%swatching as %s — ctrl-c to stop%s\n", dim, c.cfg.Nick, reset)

	for {
		var ev struct {
			Type    string          `json:"type"`
			UserID  int64           `json:"userId"`
			Nick    string          `json:"nick"`
			Online  bool            `json:"online"`
			Message json.RawMessage `json:"message"`
		}
		if err := conn.ReadJSON(&ev); err != nil {
			return err
		}
		switch ev.Type {
		case "message", "group_message":
			var m message
			if err := json.Unmarshal(ev.Message, &m); err != nil {
				continue
			}
			who := fmt.Sprintf("user %d", m.SenderID)
			if all, err := c.convos(); err == nil {
				for _, cv := range all {
					if !cv.isGroup && cv.id == m.SenderID {
						who = cv.name
					}
					if cv.isGroup && cv.id == m.GroupID {
						who = cv.name
					}
				}
			}
			printMessage(m, who, me.ID)
		case "friend_request":
			fmt.Printf("%s* %s sent you a friend request%s\n", green, ev.Nick, reset)
		case "presence":
			// Too noisy to print by default.
		}
	}
}

// watchPlain is `tb watch -plain`; see cmdWatch.
func watchPlain(c *client) error {
	u, err := url.Parse(c.cfg.Server)
	if err != nil {
		return err
	}
	scheme := "wss"
	if u.Scheme == "http" {
		scheme = "ws"
	}
	wsURL := fmt.Sprintf("%s://%s/api/events", scheme, u.Host)

	var me user
	if err := c.do("GET", "/api/me", nil, &me); err != nil {
		return err
	}

	names := newNickCache(c)
	backoff := time.Second
	var downSince time.Time
	warned := false

	for {
		hdr := http.Header{}
		hdr.Set("Cookie", "tb_session="+c.cfg.Session)
		conn, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
		if err != nil {
			if resp != nil && resp.StatusCode == http.StatusUnauthorized {
				// Not transient: nothing will fix this without a human.
				fmt.Println("!! tb watch: session expired — run `tb login " + c.cfg.Nick + "`")
				return errors.New("session expired")
			}
			if downSince.IsZero() {
				downSince = time.Now()
			}
			// One notice once an outage is clearly not a blip, not one per retry.
			if !warned && time.Since(downSince) > 2*time.Minute {
				fmt.Printf("!! tb watch: can't reach %s for %s, still retrying (%v)\n",
					u.Host, time.Since(downSince).Round(time.Second), err)
				warned = true
			}
			time.Sleep(backoff)
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}
		if warned {
			fmt.Printf("!! tb watch: reconnected to %s\n", u.Host)
		}
		backoff, downSince, warned = time.Second, time.Time{}, false

		readPlain(conn, me.ID, names)
		conn.Close()
		time.Sleep(time.Second) // don't spin if the server closes us immediately
	}
}

// readPlain prints messages from one socket until it errors.
func readPlain(conn *websocket.Conn, meID int64, names *nickCache) {
	for {
		var ev struct {
			Type    string          `json:"type"`
			Nick    string          `json:"nick"`
			Message json.RawMessage `json:"message"`
		}
		if err := conn.ReadJSON(&ev); err != nil {
			return
		}
		switch ev.Type {
		case "message", "group_message":
			var m message
			if json.Unmarshal(ev.Message, &m) != nil || m.SenderID == meID {
				continue
			}
			where := "[dm]"
			if m.GroupID != 0 {
				where = "[#" + strings.TrimPrefix(names.group(m.GroupID), "#") + "]"
			}
			fmt.Printf("%s %s: %s\n", where, names.user(m.SenderID, m.GroupID), plainBody(m))
		case "friend_request":
			fmt.Printf("[friend-request] %s wants to be friends\n", ev.Nick)
		case "group_invite":
			fmt.Printf("[group-invite] from %s\n", ev.Nick)
		}
	}
}

// plainBody folds a message onto one line and names any attachment.
func plainBody(m message) string {
	body := strings.Join(strings.Fields(strings.ReplaceAll(m.Body, "\n", " ⏎ ")), " ")
	if m.MediaKind != "" || m.ImageURL != "" {
		kind := m.MediaKind
		if kind == "" {
			kind = "image"
		}
		att := "[" + kind
		if m.MediaName != "" {
			att += ": " + m.MediaName
		}
		att += "]"
		if body == "" {
			return att
		}
		body += " " + att
	}
	if body == "" {
		return "(empty)"
	}
	return body
}

// nickCache resolves ids to names for the plain watcher, refreshing on a miss:
// a group member you aren't friends with isn't in your friend list, so their
// nick has to come from that group's member list.
type nickCache struct {
	c      *client
	users  map[int64]string
	groups map[int64]string
}

func newNickCache(c *client) *nickCache {
	n := &nickCache{c: c, users: map[int64]string{}, groups: map[int64]string{}}
	n.refresh()
	return n
}

func (n *nickCache) refresh() {
	var fs []friend
	if n.c.do("GET", "/api/friends", nil, &fs) == nil {
		for _, f := range fs {
			n.users[f.User.ID] = f.User.Nick
		}
	}
	var gs []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	if n.c.do("GET", "/api/groups", nil, &gs) == nil {
		for _, g := range gs {
			n.groups[g.ID] = g.Name
		}
	}
}

func (n *nickCache) group(id int64) string {
	if name, ok := n.groups[id]; ok {
		return name
	}
	n.refresh()
	if name, ok := n.groups[id]; ok {
		return name
	}
	return fmt.Sprintf("group %d", id)
}

func (n *nickCache) user(id, groupID int64) string {
	if name, ok := n.users[id]; ok {
		return name
	}
	if groupID != 0 {
		var members []user
		if n.c.do("GET", fmt.Sprintf("/api/groups/members?group=%d", groupID), nil, &members) == nil {
			for _, m := range members {
				n.users[m.ID] = m.Nick
			}
		}
	} else {
		n.refresh()
	}
	if name, ok := n.users[id]; ok {
		return name
	}
	return fmt.Sprintf("user %d", id)
}

func usage() {
	fmt.Fprint(os.Stderr, `tb — take-back from the terminal

  tb login [-register] [-server URL] <nick>   log in (stores session)
  tb inbox                                    conversations, newest first
  tb read [-n N] <nick|#group>                show a conversation, mark read
  tb send <nick|#group> <message...>          send a message
  tb add <nick>                               send a friend request
  tb accept [nick]                            accept incoming friend request(s)
  tb react <nick|#group> <emoji> [msgId]      react to a message (latest if no id)
  tb wait [-timeout D]                        block until ONE new message, print it, exit
  tb watch [-plain]                           live-tail incoming messages
                                              (-plain: one line each, reconnects; for scripts)
  tb whoami                                   show the logged-in account

Run with no command for the inbox.
`)
}

func main() {
	cfg := loadConfig()
	c := newClient(cfg)

	args := os.Args[1:]
	cmd := "inbox"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}

	var err error
	switch cmd {
	case "login":
		err = cmdLogin(c, args)
	case "inbox", "ls":
		err = cmdInbox(c, args)
	case "read":
		err = cmdRead(c, args)
	case "send":
		err = cmdSend(c, args)
	case "add":
		err = cmdAdd(c, args)
	case "accept":
		err = cmdAccept(c, args)
	case "react":
		err = cmdReact(c, args)
	case "wait":
		err = cmdWait(c, args)
	case "watch":
		err = cmdWatch(c, args)
	case "whoami":
		var me user
		if err = c.do("GET", "/api/me", nil, &me); err == nil {
			fmt.Printf("%s (id %d) on %s\n", me.Nick, me.ID, cfg.Server)
		}
	case "-h", "--help", "help":
		usage()
		return
	default:
		usage()
		os.Exit(2)
	}

	if err != nil {
		if errors.Is(err, errUnauthorized) {
			fmt.Fprintln(os.Stderr, "not logged in — run `tb login <nick>`")
			os.Exit(1)
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
