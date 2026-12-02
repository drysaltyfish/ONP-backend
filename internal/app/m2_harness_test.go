// The milestone acceptance harness: one assembled application, one tenant
// created through the public registration path, authenticated clients and the
// few transports the eight demonstration steps need (JSON, multipart upload,
// artifact download and the collaborative WebSocket).
//
// The run starts where an operator starts: bootstrap the platform
// administrator, log in, create a tenant and log in as its administrator. Every
// later call is a plain HTTP request against the production middleware chain, so
// the acceptance cases exercise the same edge a client does (spec §9.1).
package app_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/crdt"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/gorilla/websocket"
)

// The acceptance accounts. The platform administrator is bootstrapped through
// the identity service (the process does the same on first start); the tenant
// administrator and every member are created through the API with the shared
// test password, so a case can sign any of them in.
const (
	m2AdminUsername    = "acceptance-admin"
	m2AdminEmail       = "acceptance-admin@example.test"
	m2TenantName       = "M2 验收租户"
	m2TenantAdminName  = "acceptance-owner"
	m2TenantAdminEmail = "acceptance-owner@example.test"
)

// m2Run is one milestone acceptance run: the assembled application, the
// platform administrator session, the tenant and its administrator session.
type m2Run struct {
	t      *testing.T
	stack  *testutil.Stack
	tenant string
	user   string
	// artifactDir is the artifact root of the run, published before app.Build
	// reads ARTIFACT_DIR; clk is the movable clock when a case asked for one.
	artifactDir string
	clk         *m2Clock
	// platform is the platform administrator (no tenant); owner is the tenant
	// administrator every case acts as unless it says otherwise.
	platform *m2Client
	owner    *m2Client
}

// m2Clock is the acceptance clock: real time plus an offset, so a case can
// travel past the seven day artifact window instead of waiting for it. Session
// tokens are validated against real time by the JWT library, so moving this
// clock never invalidates the sessions the run holds.
type m2Clock struct {
	mu     sync.Mutex
	offset time.Duration
}

// Now reads the acceptance time.
func (c *m2Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().UTC().Add(c.offset)
}

// advance moves the acceptance clock forward for the rest of the case.
func (c *m2Clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.offset += d
}

// newM2Run assembles the run over the system clock.
func newM2Run(t *testing.T) *m2Run {
	t.Helper()
	return newM2RunWith(t, nil)
}

// newM2RunWith assembles the application, starts the job workers and signs the
// two acceptance accounts in. The worker pool is started here because NewStack
// stops before the production loops: without it an import, an export or a table
// restore would stay pending forever.
func newM2RunWith(t *testing.T, acceptanceClock *m2Clock) *m2Run {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("ARTIFACT_DIR", dir)
	opts := testutil.StackOptions{}
	if acceptanceClock != nil {
		// A typed nil would still satisfy the interface and panic on the first
		// Now() call of a background loop, so the seam is set only when asked for.
		opts.Clock = acceptanceClock
	}
	stack := testutil.NewStackWith(t, opts)
	ctx, cancel := context.WithCancel(context.Background())
	stack.Runtime.Jobs.Start(ctx)
	t.Cleanup(func() {
		stack.Runtime.Jobs.Close()
		cancel()
	})
	if _, err := stack.Runtime.Identity.Bootstrap(ctx, m2AdminUsername, m2AdminEmail, testutil.DefaultPassword); err != nil {
		t.Fatalf("bootstrap the platform administrator: %v", err)
	}
	run := &m2Run{t: t, stack: stack, artifactDir: dir, clk: acceptanceClock}
	run.platform = run.anonymous().signIn(m2AdminUsername, testutil.DefaultPassword)
	created := run.platform.do(http.MethodPost, "/v1/tenants", map[string]any{
		"name": m2TenantName, "admin_username": m2TenantAdminName,
		"admin_password": testutil.DefaultPassword, "admin_email": m2TenantAdminEmail,
	}).must(http.StatusCreated)
	run.tenant = created.text("id")
	run.owner = run.anonymous().signIn(m2TenantAdminName, testutil.DefaultPassword)
	run.user = run.owner.userID()
	// The acceptance run is a demonstration, not a load test: the per-user token
	// bucket of the rate limiter would pace the eight steps. Raising it keeps the
	// run deterministic without touching the pipeline it exercises.
	run.liftRateLimit()
	return run
}

// liftRateLimit raises the request rates of the accepted tenant. A tenant
// override may only lower the global value, so the platform ceiling goes up to
// the same levels first (ticket 16); the values stay exactly what the
// acceptance run needs instead of being trimmed to the smallest legal number.
func (r *m2Run) liftRateLimit() {
	r.t.Helper()
	limits := map[string]any{
		"limit.rate_user": 5_000, "limit.rate_tenant": 10_000,
	}
	r.platform.do(http.MethodPut, "/v1/admin/limits", limits).must(http.StatusNoContent)
	r.owner.do(http.MethodPut, "/v1/admin/limits", limits).must(http.StatusNoContent)
}

// anonymous returns a client without credentials, for the login endpoint.
func (r *m2Run) anonymous() *m2Client {
	return &m2Client{t: r.t, base: r.stack.Server.URL, http: &http.Client{Timeout: 120 * time.Second}}
}

// signIn logs one account in and returns an authenticated client. The login is
// the production credential path, so the token every later request carries is a
// real session token and not the test bridge of testutil.
func (c *m2Client) signIn(username, password string) *m2Client {
	c.t.Helper()
	res := c.do(http.MethodPost, "/v1/auth/login", map[string]any{
		"username": username, "password": password,
	}).must(http.StatusOK)
	token := res.text("access_token")
	if token == "" {
		c.t.Fatalf("login %s returned no access token: %s", username, res.raw)
	}
	signed := *c
	signed.token = token
	return &signed
}

// userID decodes the subject of the session token. The acceptance cases need the
// identity of the caller they act as (a mention names a user id), and reading it
// from the endpoint the client reads it from keeps the run free of database
// inspection.
func (c *m2Client) userID() string {
	c.t.Helper()
	if c.cachedUserID != "" {
		return c.cachedUserID
	}
	res := c.do(http.MethodGet, "/v1/auth/me", nil).must(http.StatusOK)
	c.cachedUserID = res.text("user_id")
	if c.cachedUserID == "" {
		if user, ok := res.member("user").(map[string]any); ok {
			c.cachedUserID, _ = user["id"].(string)
		}
	}
	if c.cachedUserID == "" {
		c.t.Fatalf("/v1/auth/me returned no user id: %s", res.raw)
	}
	return c.cachedUserID
}

// m2Client is one authenticated caller of the acceptance run.
type m2Client struct {
	t     *testing.T
	base  string
	http  *http.Client
	token string

	cachedUserID string
}

// do sends one JSON request (nil body for a read) and decodes the answer.
func (c *m2Client) do(method, path string, body any) m2Response {
	c.t.Helper()
	return c.request(method, path, body, nil)
}

// request sends one request with an optional prepared body and content type.
func (c *m2Client) request(method, path string, body any, prepared *preparedBody) m2Response {
	c.t.Helper()
	var reader io.Reader
	contentType := ""
	switch {
	case prepared != nil:
		reader = bytes.NewReader(prepared.raw)
		contentType = prepared.contentType
	case body != nil:
		raw, err := json.Marshal(body)
		if err != nil {
			c.t.Fatalf("encode the %s %s body: %v", method, path, err)
		}
		reader = bytes.NewReader(raw)
		contentType = "application/json"
	}
	req, err := http.NewRequest(method, c.base+path, reader)
	if err != nil {
		c.t.Fatalf("build %s %s: %v", method, path, err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := c.http.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		c.t.Fatalf("read the %s %s answer: %v", method, path, err)
	}
	out := m2Response{t: c.t, method: method, path: path, status: res.StatusCode, raw: raw, header: res.Header}
	if len(bytes.TrimSpace(raw)) > 0 && json.Valid(raw) {
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err == nil {
			out.body = decoded
		}
	}
	return out
}

// preparedBody is a body rendered before the request (a multipart upload).
type preparedBody struct {
	raw         []byte
	contentType string
}

// upload posts one file as a multipart form with the given text members.
func (c *m2Client) upload(path, filename string, content []byte, fields map[string]string) m2Response {
	c.t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		c.t.Fatalf("create the upload part: %v", err)
	}
	if _, err := part.Write(content); err != nil {
		c.t.Fatalf("write the upload part: %v", err)
	}
	for key, value := range fields {
		if err := writer.WriteField(key, value); err != nil {
			c.t.Fatalf("write the %s form field: %v", key, err)
		}
	}
	if err := writer.Close(); err != nil {
		c.t.Fatalf("close the multipart writer: %v", err)
	}
	return c.request(http.MethodPost, path, nil, &preparedBody{raw: body.Bytes(), contentType: writer.FormDataContentType()})
}

// m2Response is one decoded answer of the acceptance run. A JSON object body is
// decoded into body; every other answer keeps only the status and the raw bytes.
type m2Response struct {
	t      *testing.T
	method string
	path   string
	status int
	raw    []byte
	header http.Header
	body   map[string]any
}

// must asserts the status and returns the response for chaining.
func (r m2Response) must(want int) m2Response {
	r.t.Helper()
	if r.status != want {
		r.t.Fatalf("%s %s = %d, want %d: %s", r.method, r.path, r.status, want, r.raw)
	}
	return r
}

// mustFail asserts the status and returns the documented error code of the
// canonical envelope {error:{code,message,request_id,details}}.
func (r m2Response) mustFail(want int) string {
	r.t.Helper()
	r.must(want)
	if got := r.code(); got == "" {
		r.t.Fatalf("%s %s carried no error code: %s", r.method, r.path, r.raw)
	}
	return r.code()
}

// code is error.code of the canonical envelope.
func (r m2Response) code() string {
	envelope, _ := r.body["error"].(map[string]any)
	code, _ := envelope["code"].(string)
	return code
}

// member reads one member of the decoded object.
func (r m2Response) member(key string) any {
	value, _ := r.body[key]
	return value
}

// text reads one string member of the decoded object.
func (r m2Response) text(key string) string {
	value, _ := r.body[key].(string)
	return value
}

// number reads one numeric member of the decoded object.
func (r m2Response) number(key string) float64 {
	value, ok := r.body[key].(float64)
	if !ok {
		r.t.Fatalf("%s %s: member %q is %T, want a number: %s", r.method, r.path, key, r.body[key], r.raw)
	}
	return value
}

// object reads one nested object member.
func (r m2Response) object(key string) map[string]any {
	value, _ := r.body[key].(map[string]any)
	return value
}

// objects reads one array of objects member (an item page).
func (r m2Response) objects(key string) []map[string]any {
	raw, _ := r.body[key].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, entry := range raw {
		if object, ok := entry.(map[string]any); ok {
			out = append(out, object)
		}
	}
	return out
}

// items reads the items member of a page.
func (r m2Response) items() []map[string]any { return r.objects("items") }

// id reads the id member of a created resource.
func (r m2Response) id() string {
	r.t.Helper()
	id := r.text("id")
	if id == "" {
		r.t.Fatalf("%s %s returned no id: %s", r.method, r.path, r.raw)
	}
	return id
}

// m2Object reads one member of a decoded object and fails with the object in the
// message when the member is absent.
func m2Object(t *testing.T, object map[string]any, key string) map[string]any {
	t.Helper()
	value, ok := object[key].(map[string]any)
	if !ok {
		t.Fatalf("member %q is %T, want an object: %v", key, object[key], object)
	}
	return value
}

// m2String reads one string member of a decoded object.
func m2String(t *testing.T, object map[string]any, key string) string {
	t.Helper()
	value, _ := object[key].(string)
	return value
}

// m2Float reads one numeric member of a decoded object.
func m2Float(t *testing.T, object map[string]any, key string) float64 {
	t.Helper()
	value, ok := object[key].(float64)
	if !ok {
		t.Fatalf("member %q is %T, want a number: %v", key, object[key], object)
	}
	return value
}

// m2Data reads the data object of a record.
func m2Data(t *testing.T, record map[string]any) map[string]any {
	t.Helper()
	return m2Object(t, record, "data")
}

// waitJob polls GET /v1/jobs/{job_id} until the job reaches a terminal state and
// returns the decoded job. A job that has not finished inside the deadline fails
// the case with the last observed state, which is what an operator would see.
func (c *m2Client) waitJob(id string) map[string]any {
	c.t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	last := map[string]any{}
	for time.Now().Before(deadline) {
		res := c.do(http.MethodGet, "/v1/jobs/"+id, nil).must(http.StatusOK)
		last = res.body
		switch res.text("status") {
		case "succeeded", "failed", "cancelled", "expired":
			return res.body
		}
		time.Sleep(25 * time.Millisecond)
	}
	c.t.Fatalf("job %s did not finish: %v", id, last)
	return nil
}

// download fetches one artifact content URL and returns the bytes.
func (c *m2Client) download(url string) []byte {
	c.t.Helper()
	res := c.do(http.MethodGet, url, nil).must(http.StatusOK)
	return res.raw
}

// csvFile renders a CSV upload body from a header and its rows.
func csvFile(header string, rows ...string) []byte {
	lines := append([]string{header}, rows...)
	return []byte(strings.Join(lines, "\n") + "\n")
}

// parseCSV decodes a CSV artifact into records.
func parseCSV(t *testing.T, raw []byte) [][]string {
	t.Helper()
	records, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
	if err != nil {
		t.Fatalf("parse the CSV artifact: %v (%q)", err, raw)
	}
	return records
}

// csvTable decodes a CSV artifact with a header row into one object per row,
// keyed by column name.
func csvTable(t *testing.T, raw []byte) []map[string]string {
	t.Helper()
	records := parseCSV(t, raw)
	if len(records) == 0 {
		t.Fatalf("the CSV artifact is empty")
	}
	header := records[0]
	out := make([]map[string]string, 0, len(records)-1)
	for _, row := range records[1:] {
		entry := make(map[string]string, len(header))
		for index, name := range header {
			if index < len(row) {
				entry[name] = row[index]
			}
		}
		out = append(out, entry)
	}
	return out
}

// m2TextPeer is one collaborative text client: the socket plus the document it
// synced from the server, which is what a Yjs client holds.
type m2TextPeer struct {
	t    *testing.T
	conn *websocket.Conn
	doc  *crdt.Doc
	sv   []byte
}

// textPeer connects one text client to the collaboration channel of a table.
func (c *m2Client) textPeer(tableID string) *m2TextPeer {
	c.t.Helper()
	return c.textPeerWith(tableID, crdt.New(0), nil)
}

// textPeerWith connects a text client that already holds a document and a state
// vector, which is what a client reconnecting after a dropout holds.
func (c *m2Client) textPeerWith(tableID string, doc *crdt.Doc, sv []byte) *m2TextPeer {
	c.t.Helper()
	url := "ws" + strings.TrimPrefix(c.base, "http") + "/v1/collab?table_id=" + tableID +
		"&access_token=" + c.token
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		c.t.Fatalf("dial the collaboration channel: %v", err)
	}
	c.t.Cleanup(func() { _ = conn.Close() })
	peer := &m2TextPeer{t: c.t, conn: conn, doc: doc, sv: sv}
	peer.next("hello")
	return peer
}

// next reads frames until one of the wanted types arrives, integrating the text
// deltas of the op broadcasts it passes, so waiting for one frame never drops
// the characters of another.
func (p *m2TextPeer) next(types ...string) map[string]any {
	p.t.Helper()
	want := make(map[string]struct{}, len(types))
	for _, typ := range types {
		want[typ] = struct{}{}
	}
	for {
		if err := p.conn.SetReadDeadline(time.Now().Add(m2FrameBudget(10 * time.Second))); err != nil {
			p.t.Fatalf("arm the read deadline: %v", err)
		}
		_, data, err := p.conn.ReadMessage()
		if err != nil {
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			p.t.Logf("collaboration channel stalled; goroutine stacks (%d bytes):\n%s", n, buf[:n])
			p.t.Fatalf("read the collaboration channel (want %v): %v", types, err)
		}
		var frame map[string]any
		if err := json.Unmarshal(data, &frame); err != nil {
			p.t.Fatalf("decode a collaboration frame: %v (%s)", err, data)
		}
		p.absorb(frame)
		if typ, _ := frame["type"].(string); inSet(want, typ) {
			return frame
		}
	}
}

// m2FrameBudget is the read budget of one collaboration frame, and it repeats
// internal/collab's rule on purpose: same number, same explanation.
//
// `go test ./...` runs with the default -p = GOMAXPROCS, so up to GOMAXPROCS
// test binaries run at once and each of them starts its own PostgreSQL server.
// A frame's arrival time is set by that load, not by the protocol, so a flat
// deadline turns a busy machine into a red gate. This test used to arm the
// socket once at dial with 60s and never refresh it: the whole connection — the
// hello, three operations, the REST reads between them and the reconnect — had
// to finish inside one 60s window, and at b521874 `go test ./...` caught it at
// 65.4s. Arming per read makes the budget mean what the assertion means (one
// frame), and scaling it by GOMAXPROCS makes it track the gate's own load.
//
// ONP_COLLAB_WAIT_TIMEOUT overrides it for a slower machine or a hand-picked -p.
// m2FrameFloor mirrors the collab floor: a two-core runner must still get a
// budget large enough for embedded-postgres plus -race.
const m2FrameFloor = 2 * time.Minute

func m2FrameBudget(base time.Duration) time.Duration {
	if raw := os.Getenv("ONP_COLLAB_WAIT_TIMEOUT"); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil || parsed <= 0 {
			panic("ONP_COLLAB_WAIT_TIMEOUT must be a positive duration, got " + raw)
		}
		return parsed
	}
	if d := base * time.Duration(max(1, runtime.GOMAXPROCS(0))); d > m2FrameFloor {
		return d
	}
	return m2FrameFloor
}

// absorb integrates the text delta of an op broadcast into the local document.
func (p *m2TextPeer) absorb(frame map[string]any) {
	if typ, _ := frame["type"].(string); typ != "op_applied" {
		return
	}
	if update, ok := frame["text_update"].(string); ok && update != "" {
		p.apply(frame, update)
	}
}

// apply installs one base64 update in the local document and moves the state
// vector forward, exactly like a Yjs client applying a remote update.
func (p *m2TextPeer) apply(frame map[string]any, encoded string) {
	p.t.Helper()
	update, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		p.t.Fatalf("frame member text_update is not base64: %v (%v)", err, frame)
	}
	if err := p.doc.ApplyUpdate(update); err != nil {
		p.t.Fatalf("the local document rejected an update: %v", err)
	}
	p.sv = p.doc.StateVector()
}

// edit applies one local change and returns the update that carries it.
func (p *m2TextPeer) edit(change func(doc *crdt.Doc)) []byte {
	p.t.Helper()
	change(p.doc)
	update, err := p.doc.Diff(p.sv)
	if err != nil {
		p.t.Fatalf("diff the local document: %v", err)
	}
	p.sv = p.doc.StateVector()
	return update
}

// sendTextOp submits one text operation carrying a Yjs update.
func (p *m2TextPeer) sendTextOp(opID, recordID, fieldID string, baseVersion int, update []byte) {
	p.t.Helper()
	p.send(map[string]any{
		"type": "op", "id": opID, "record_id": recordID, "field_id": fieldID,
		"base_version": baseVersion,
		"text_update":  base64.StdEncoding.EncodeToString(update),
	})
}

// send writes one frame.
func (p *m2TextPeer) send(frame map[string]any) {
	p.t.Helper()
	raw, err := json.Marshal(frame)
	if err != nil {
		p.t.Fatalf("encode a collaboration frame: %v", err)
	}
	if err := p.conn.WriteMessage(websocket.TextMessage, raw); err != nil {
		p.t.Fatalf("send a collaboration frame: %v", err)
	}
}

// sync asks the server for what this peer is missing and adopts the answer. A
// snapshot replaces the local document (it is not an increment).
func (p *m2TextPeer) sync(recordID, fieldID string) map[string]any {
	p.t.Helper()
	request := map[string]any{"type": "text_state", "record_id": recordID, "field_id": fieldID}
	if len(p.sv) > 0 {
		request["state_vector"] = base64.StdEncoding.EncodeToString(p.sv)
	}
	p.send(request)
	frame := p.next("text_update", "text_snapshot")
	if typ, _ := frame["type"].(string); typ == "text_snapshot" {
		p.doc = crdt.New(0)
	}
	if update, ok := frame["update"].(string); ok && update != "" {
		p.apply(frame, update)
	}
	return frame
}

// text is the rendered text of the local document.
func (p *m2TextPeer) text() string {
	return p.doc.Text()
}

// inSet reports whether value is one of the wanted frame types.
func inSet(want map[string]struct{}, value string) bool {
	_, ok := want[value]
	return ok
}
