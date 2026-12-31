// Package crew carries a crew's local document to its board on weside and
// brings the board and its entries back as local files. It knows no rule of the
// board: what a row or an entry means is the plugin's and weside's business.
//
// # Outcomes of a send
//
// weside stores a batch whole or not at all, so what counts is which answer came:
//
//   - stored: the batch is the ground of the next delta, and the results in it are
//     done (their files go).
//   - stored, answer lost: the next batch is built on the same ground again. weside
//     answers a repeated one with 200 and one that no longer fits with "out of
//     step". Nothing is logged twice.
//   - out of step (crew-resync-required): state is read, then a full batch. weside
//     says it to a full batch too, one sent before the batch it holds; then a new
//     one follows after a growing pause.
//   - refused for its content (422) or its size (413): the document is not sent
//     again until it or what weside accepts changes; meanwhile the heartbeats name
//     place and field.
//   - refused for the load in it: the load alone is held back, and one that says
//     "not read" goes in its place. After a pause the real one is tried again. If
//     weside refuses the other one too, batches go without a load until weside, asked
//     again, still names it as accepted.
//   - refused for commands, command_reach or message_to: that field alone is left
//     out, and tried again after the same pause.
//   - network, 429, 5xx: growing pauses up to five minutes. The next send carries the
//     newest state, so a value overwritten meanwhile is not in weside's history.
//   - no login any more, or one of another account than the carrier was started
//     for: the stream ends at the next look and nothing is sent until that login
//     is there again.
//   - an answer no retry repairs (login, second factor, no such circle, another
//     machine's board): said once, then silence until the cause may have gone
//     (released).
//
// # Entries
//
// weside stops sending an entry at its receipt. So its file is flushed to disk
// first and the receipt goes out after that, and a failed write ends the
// process without one. A move of the board ends every entry on weside. The
// machine that lost the board hears it as a refusal and takes all entries
// without a result away from the applier (stopped/, where only the id stays of a
// message and of an entry whose kind cannot be told). One that was cut off
// meanwhile sees it in the board's moved_at, compared with the one in each file
// before a stream is opened. Results wait in their files until a batch with
// them is confirmed, across restarts.
//
// # Answers given at the terminal
//
// An answer to a companion's question lies in <circle id>.answers/<answer id>.json
// and goes out on the route the app answers by, not in a batch. It needs a login
// and nothing else: a refused batch, a moved board and a missing or unknown
// document do not hold it up. What the carrier keeps to:
//
//   - Sent are kind, text, client_answer_id, question_written_at and seen_answer as
//     they stand in the file, at the click's time. No other field of the file is
//     sent. weside counts one client_answer_id once.
//   - Two answers to one question go in the order of answered_at. Those to
//     different questions do not wait for each other, but for a network, a login
//     and a 429 that concern all.
//   - The file goes once weside has the answer, or once <answer id>.outcome.json
//     says why it does not count: superseded, changed, withdrawn, or refused with
//     signed_out, second_factor, no_circle or not_taken. First the board file is
//     brought up to date, then the outcome is written, then the answer is deleted.
//     An answer that has an outcome is never sent, also after a crash between the
//     two and when the outcome cannot be read. In the latter case it holds no later
//     answer to its question up, which then goes before it.
//   - not_taken is any other 4xx that is weside's own, told by its problem type.
//     Without weside's type (a proxy), and for 408, 425, 429, 5xx and a second factor
//     that could not be read, the same answer goes again after growing pauses.
//   - signed_out is a login that is not there, on this machine or for the sign-in
//     server. A 401 with a login that can be renewed ends nothing. A login that
//     cannot be read, and one of another account, keep the answer.
//   - A file that is not whole, or names no question (nor do "." and ".."), no kind, no time with its
//     zone or another id than its own, stays and is not sent.
//   - The carrier also removes the outcomes: superseded and withdrawn after a day,
//     changed and refused too, but not while the question is open, and at once when
//     the question gets an answer given after the outcome was written.
//
// If weside's reply was lost and the login was taken back before the next try, the
// outcome says refused although the answer counts.
package crew

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/weside-ai/weside-cli/internal/api"
	"github.com/weside-ai/weside-cli/internal/auth"
)

const (
	tick      = time.Second
	minGap    = 15 * time.Second // at most one batch in this time
	beat      = time.Minute      // a heartbeat when nothing changed
	silence   = 45 * time.Second // three missed heartbeats of the stream
	maxPause  = 5 * time.Minute
	maxPages  = 200
	eventRoom = 256 // a slow request must not make the stream look silent
)

// Options are what a carrier needs from its surroundings.
type Options struct {
	Circle   int
	StateDir string
	// IDFile holds the machine's id (IDPath).
	IDFile string
	// Connect returns a client of the v2 API with a token that is valid now. It is
	// called before each request.
	Connect func() (*api.Client, error)
	// Renew replaces a token weside answered 401 for (auth.RenewToken).
	Renew func(rejected string) error
	// LoginFile is where a new login is written.
	LoginFile string
	// SignedIn names the account of the login that is there now, without a request
	// (auth.SignedInAccount). A login that is gone, or of another account than
	// Account, ends the stream and the sending until the right one is there.
	SignedIn func() (account string, err error)
	// Account is the only one to send for; "" takes whoever is signed in.
	Account string
	// ConfigFile may change while the carrier runs; Reload then reads it again and
	// reports whether it names another API, whose board is another one: the
	// carrier ends. ConfigFile may be "".
	ConfigFile string
	Reload     func() (otherAPI bool)
	// Binary is the program's own file; the carrier ends when it changed. May be "".
	Binary string
	Log    func(line string)
}

// Run carries until ctx ends, or the installed program or the API URL changes.
// An error it cannot place ends it with that error; whoever started it starts it
// again.
func Run(ctx context.Context, opts *Options) error {
	f := newFiles(opts.StateDir, opts.Circle)
	release, err := f.lock()
	if err != nil {
		return err
	}
	defer release()
	c := &carrier{
		opts: opts, files: f, board: loadBoardFile(f.board()),
		events: make(chan event, eventRoom), receipts: map[string]bool{},
		settled: map[string]bool{}, held: map[string]bool{}, told: map[string]bool{},
		heldUntil: map[string]time.Time{}, verdicts: map[string]*verdict{}, waits: map[string]wait{},
		program: Watch(opts.Binary), config: Watch(opts.ConfigFile),
	}
	defer c.streams.Wait()
	defer c.closeStream()

	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		done, err := c.step(ctx)
		if err == nil {
			err = c.publish()
		}
		if done || err != nil || ctx.Err() != nil {
			return err
		}
		c.deliver(ctx)
	wait:
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				break wait
			case ev := <-c.events:
				err := c.handle(ctx, ev)
				if err == nil {
					err = c.publish()
				}
				if err != nil {
					return err
				}
			}
		}
	}
}

type carrier struct {
	opts  *Options
	files files

	// This machine.
	id         string
	idMark     mark
	doc        *document
	docMark    mark
	docProblem *Reason // a version we do not know
	docGone    bool    // at the last look
	noDocument bool
	program    *Watched
	config     *Watched

	// What goes out.
	accepts    *accepts
	askAccepts bool
	askedFor   string // the version a heartbeat named when we last asked
	askedAt    time.Time
	view       *view      // of doc and accepts; nil: to be made
	base       *confirmed // nil: the next batch with content is a full one
	revision   int64      // of the last stored batch; 0: only a full one fits
	lastSent   time.Time
	refused    *refusal
	load       loadHold
	heldUntil  map[string]time.Time // lone fields weside refused
	receipts   map[string]bool      // written durably, not yet confirmed to weside
	settled    map[string]bool      // done; a late repeat of the stream is ignored
	held       map[string]bool      // answers weside refused, not sent again
	unread     map[string]bool      // entries whose file could not be read at the last look
	unstopped  []string             // entries to stop once their file can be read; the board is elsewhere

	// What comes in.
	board    boardFile
	hasBoard bool
	movedAt  *string
	cursor   string // how far the log is read
	synced   bool   // state was read since the last cut; a full batch needs it
	syncedAt time.Time
	seeded   bool // receipts of the files a former run left are queued
	stream   *stream
	streams  sync.WaitGroup
	events   chan event

	// Answers given at the terminal.
	terminal backoff             // for all of them: network, login, 429
	waits    map[string]wait     // for one alone
	verdicts map[string]*verdict // what weside said, not yet told to the terminal

	// Trouble. One pause and one reason per direction, or a working one would
	// hide the other.
	in, out       backoff
	inErr, outErr *Reason
	final         *Reason
	loginWrong    bool // final holds as long as loginProblem says so
	login         mark // of its file, before the last request
	token         string
	dirty         bool // the board file is to be written
	saidReason    string
	told          map[string]bool
}

type backoff struct {
	pause   time.Duration
	until   time.Time
	renewed bool // a 401 was met with a renewed token already
}

func (b *backoff) ready(now time.Time) bool { return !now.Before(b.until) }

func (b *backoff) fail(now time.Time, atLeast time.Duration) {
	b.pause = min(max(tick, 2*b.pause), maxPause)
	b.until = now.Add(max(b.pause, min(atLeast, maxPause)))
}

// step does whatever is due. It reports true when the carrier has to end.
func (c *carrier) step(ctx context.Context) (done bool, err error) {
	if c.program.Changed() {
		c.opts.Log("the installed CLI changed, ending")
		return true, nil
	}
	if c.config.Changed() {
		if c.opts.Reload() {
			c.opts.Log("the API URL changed, ending")
			return true, nil
		}
		// Whatever failed may work with the new settings; only the board's place
		// is not a matter of them.
		if c.final != nil && c.final.Code != ReasonOtherMachine {
			c.final, c.loginWrong = nil, false
		}
		c.in, c.out, c.terminal = backoff{}, backoff{}, backoff{}
		clear(c.waits)
	}
	c.readDocument()
	c.readID()
	if c.final != nil && !c.loginWrong && !c.released() {
		return false, c.stopAll(c.unstopped)
	}
	if c.doc == nil && c.docProblem == nil {
		c.withoutDocument()
		return false, nil
	}
	if c.noDocument {
		c.noDocument, c.dirty = false, true
	}
	if c.id == "" {
		c.sayOnce("this machine has no id yet; waiting for the crew's collector")
		return false, nil
	}
	if r, _ := c.loginProblem(); r != nil {
		if c.final == nil || c.final.Code != r.Code {
			return false, c.haltLogin(r)
		}
		return false, nil
	}
	if c.loginWrong {
		c.final, c.loginWrong, c.dirty = nil, false, true
	}
	for _, act := range []func(context.Context) error{c.learn, c.sync, c.send, c.open} {
		if err := act(ctx); err != nil {
			return false, err
		}
		if c.final != nil || ctx.Err() != nil {
			return false, nil
		}
	}
	return false, nil
}

// withoutDocument: this machine has nothing to do with the circle, or no more.
// Then nothing is sent and no entry is taken, until there is a document again.
func (c *carrier) withoutDocument() {
	if c.noDocument {
		return
	}
	c.noDocument, c.dirty = true, true
	c.closeStream()
	c.synced = false
	c.inErr, c.outErr = nil, nil
}

func (c *carrier) readDocument() {
	m := markOf(c.files.document())
	if m.info == nil {
		switch {
		case c.doc == nil && c.docProblem == nil:
			c.sayOnce("no document yet; waiting for the crew's collector")
		case c.docGone: // two looks: it is replaced, not deleted, as a rule
			c.doc, c.view, c.docProblem, c.docMark, c.dirty = nil, nil, nil, m, true
			c.sayOnce("the document was deleted; nothing is sent")
		}
		c.docGone = true
		return
	}
	c.docGone = false
	if m.same(c.docMark) {
		return
	}
	doc, err := readDocument(c.files.document())
	var version *versionError
	switch {
	case errors.As(err, &version):
		known := SchemaVersion
		c.docProblem = &Reason{Code: ReasonVersion, Text: version.Error(), Found: &version.found, Known: &known}
		c.doc, c.view, c.dirty = nil, nil, true
		c.sayOnce(version.Error() + "; nothing is sent")
	case err != nil:
		c.sayOnce("the document cannot be read; the last one stands")
	default:
		c.dirty = c.dirty || c.docProblem != nil
		c.doc, c.view, c.docProblem = doc, nil, nil
	}
	c.docMark = m
}

// readID takes the machine's id from its file. Without a readable one the
// document's holds: this machine wrote it. The file being written anew means
// that the board was moved here.
func (c *carrier) readID() {
	m := markOf(c.opts.IDFile)
	if m.same(c.idMark) && c.id != "" {
		return
	}
	id, err := readID(c.opts.IDFile)
	if err != nil {
		if errors.Is(err, ErrNoID) {
			c.sayOnce("the file of this machine's id holds no id")
		}
		if c.id == "" && c.doc != nil {
			id = c.doc.DocumentID
		}
	}
	first := c.id == ""
	c.idMark = m
	if id == "" {
		return
	}
	c.id = id
	if !first {
		c.restart()
		if c.final != nil && c.final.Code == ReasonOtherMachine {
			c.final = nil
		}
	}
}

// restart forgets what weside knows of us, as after a start.
func (c *carrier) restart() {
	c.closeStream()
	c.base, c.revision, c.synced, c.seeded, c.unstopped = nil, 0, false, false, nil
	clear(c.receipts)
	c.in, c.out = backoff{}, backoff{}
}

// released reports whether what ended the sending may have gone. Another
// machine's board is left to readID.
func (c *carrier) released() bool {
	if c.final.Code == ReasonOtherMachine {
		return false
	}
	if markOf(c.opts.LoginFile).same(c.login) {
		return false
	}
	c.final = nil
	c.restart()
	return true
}

// --- in ------------------------------------------------------------------------

// client returns the client of one request. The login's file is marked before
// it is made: a login saved while the old one is being refused then counts as
// new (released).
func (c *carrier) client() (*api.Client, error) {
	c.login = markOf(c.opts.LoginFile)
	client, err := c.connect()
	if err != nil {
		return nil, err
	}
	c.token = client.Token
	return client, nil
}

// connect looks at the login again behind Connect, which may have renewed it and
// taken its time.
func (c *carrier) connect() (*api.Client, error) {
	client, err := c.opts.Connect()
	if err != nil {
		return nil, err
	}
	if r, _ := c.loginProblem(); r != nil {
		return nil, loginError{r}
	}
	if c.opts.Account != "" && auth.Account(client.Token) != c.opts.Account {
		return nil, loginError{otherAccount()}
	}
	return client, nil
}

// loginError is a login that is there or gone, but not one to send with.
type loginError struct{ reason *Reason }

func (e loginError) Error() string { return e.reason.Text }

func otherAccount() *Reason {
	return &Reason{Code: ReasonOtherAccount, Text: "another account is signed in than the one this carrier was started for; nothing is sent"}
}

// loginProblem reads the login that is there now and says why it is not to be
// used, nil when it is. It is asked at every look and before every request, so
// a token in memory does not outlive its login. In doubt nothing is sent. gone
// says that there is no login at all.
func (c *carrier) loginProblem() (r *Reason, gone bool) {
	account, err := c.opts.SignedIn()
	switch {
	case errors.Is(err, auth.ErrLoginRequired):
		return &Reason{Code: ReasonLogin, Text: loginGone}, true
	case err != nil:
		return &Reason{Code: ReasonLogin, Text: "the login cannot be read; nothing is sent. If it stays so, run: weside auth login"}, false
	case c.opts.Account != "" && account != c.opts.Account: // one without a name is another one
		return otherAccount(), false
	}
	return nil, false
}

const loginGone = "the login was revoked or is missing; run: weside auth login"

func (c *carrier) path(rest string) string {
	return "/crew/" + strconv.Itoa(c.opts.Circle) + rest
}

func (c *carrier) get(ctx context.Context, path string, result any) error {
	client, err := c.client()
	if err != nil {
		return err
	}
	if err := client.Get(ctx, path, result); err != nil {
		return err
	}
	c.in.renewed = false // the token is good
	return nil
}

// learn asks what weside accepts: at the start, after a refusal and when a
// heartbeat names another version. For a load that is held out it asks again too,
// but a failure of that question alone disturbs nothing.
func (c *carrier) learn(ctx context.Context) error {
	now := time.Now()
	needed := c.accepts == nil || c.askAccepts
	if !needed && !c.load.asks(now) || !c.in.ready(now) {
		return nil
	}
	var answer struct {
		Accepts *accepts `json:"accepts"`
	}
	c.askedAt = now
	err := c.get(ctx, "/crew", &answer)
	if err == nil && (answer.Accepts == nil || len(answer.Accepts.Kinds) == 0) {
		err = errors.New("weside does not say what it accepts")
	}
	if err != nil && !needed {
		c.load.until = now.Add(loadPause)
		return nil
	}
	if err != nil {
		return c.failed(ctx, err, &c.in, &c.inErr)
	}
	c.askAccepts = false
	if c.load.asks(now) {
		c.load = loadHold{}
	}
	if c.accepts == nil || c.accepts.Version != answer.Accepts.Version {
		c.accepts, c.view, c.load = answer.Accepts, nil, loadHold{}
		clear(c.heldUntil)
		if c.refused != nil && c.refused.ofDocument() {
			c.refused, c.dirty = nil, true // refused by other rules than these
		}
	}
	return nil
}

// sync reads the board: the lanes' day, then the state, then what was logged
// between the two. Entries a move has ended are stopped here, before a stream
// is opened.
func (c *carrier) sync(ctx context.Context) error {
	if c.synced || c.accepts == nil || !c.in.ready(time.Now()) {
		return nil
	}
	if err := c.readBoard(ctx); err != nil {
		return c.failed(ctx, err, &c.in, &c.inErr)
	}
	c.synced, c.syncedAt = true, time.Now()
	c.heard(&c.inErr)
	c.confirmRead()
	return c.adopt()
}

func (c *carrier) readBoard(ctx context.Context) error {
	lanes := boardFile{State: map[string]any{}}
	cursor, _, err := c.readLog(ctx, "", func(page *changesPage) {
		for _, row := range page.Changes {
			if kind := row["kind"]; kind == "session" || kind == "carrier" || kind == "source" {
				lanes.Changes = append(lanes.Changes, row)
			}
		}
	})
	if err != nil {
		return err
	}
	state, err := c.readState(ctx)
	if err != nil {
		return err
	}
	atState := str(state["cursor"])
	c.board.State, c.board.Changes = state, append([]map[string]any{}, lanes.Changes...)
	c.setCursor(cursor)
	if atState == cursor {
		return nil
	}
	_, err = c.follow(ctx)
	return err
}

func (c *carrier) readState(ctx context.Context) (map[string]any, error) {
	var state map[string]any
	if err := c.get(ctx, c.path("/state"), &state); err != nil {
		return nil, err
	}
	if state == nil {
		return nil, errors.New("an empty state")
	}
	return state, nil
}

func (c *carrier) setCursor(cursor string) {
	c.cursor = cursor
	c.board.State["cursor"] = cursor
}

// readLog pages through the log after a cursor ("" for the last day). It
// returns the cursor behind the last page and whether nothing was missing.
func (c *carrier) readLog(ctx context.Context, after string, take func(*changesPage)) (cursor string, complete bool, err error) {
	complete = true
	for range maxPages {
		path := c.path("/changes")
		if after != "" {
			path += "?after=" + url.QueryEscape(after)
		}
		var page changesPage
		if err := c.get(ctx, path, &page); err != nil {
			return "", false, err
		}
		take(&page)
		complete = complete && page.Complete
		if !page.More || page.Cursor == after {
			return page.Cursor, complete, nil
		}
		after = page.Cursor
	}
	return after, false, nil
}

// follow reads the log on from our cursor. gap reports that rows were missing,
// so the state no longer follows from them.
func (c *carrier) follow(ctx context.Context) (gap bool, err error) {
	var rows []map[string]any
	var last *changesPage
	cursor, complete, err := c.readLog(ctx, c.cursor, func(page *changesPage) {
		rows, last = append(rows, page.Changes...), page
	})
	if err != nil {
		return false, err
	}
	whole := c.board.apply(rows)
	c.board.State["sources"], c.board.State["board"] = last.Sources, last.Board
	if complete && !whole {
		state, err := c.readState(ctx)
		if err != nil {
			c.synced = false // the rows are taken, so they must not be read again from here
			return false, err
		}
		c.board.State = state
	}
	c.setCursor(cursor)
	return !complete, nil
}

// confirmRead notes that what the board file holds is weside's word of now.
func (c *carrier) confirmRead() {
	now := time.Now()
	at := stamp(now)
	c.board.ReadAt = &at
	c.board.forget(now)
	c.dirty = true
}

// adopt takes over the board's head as just read: entries of an earlier time of
// this board here are stopped.
func (c *carrier) adopt() error {
	head, _ := c.board.State["board"].(map[string]any)
	c.hasBoard = len(head) > 0
	c.movedAt = strPtr(head["moved_at"])
	entries, err := c.files.heldEntries()
	if err != nil {
		return err
	}
	unread := map[string]bool{}
	for _, e := range entries {
		switch {
		case e.unread:
			unread[e.id] = true
			c.sayOnce("the file of entry " + e.id + " cannot be read; it stays and is looked at again")
		case !e.hasResult && (e.DocumentID != c.id || !samePtr(e.MovedAt, c.movedAt)):
			if err := c.stopEntry(e.id); err != nil {
				return err
			}
		case e.DocumentID != c.id: // its result goes nowhere; deleted once weside took a batch of ours
		case !c.seeded || c.unread[e.id]:
			c.receipts[e.id] = true
		}
	}
	c.unread = unread
	c.seeded = true
	return nil
}

func (c *carrier) stopEntry(id string) error {
	delete(c.receipts, id)
	if err := c.files.stop(id); err != nil {
		return fmt.Errorf("stopping an entry: %w", err)
	}
	c.opts.Log("entry " + id + " ended with a move of the board; it is not applied")
	return nil
}

type stream struct {
	token  string
	login  mark
	cancel context.CancelCauseFunc
	closed chan struct{}
	opened time.Time
}

type event struct {
	from *stream
	name string // of the frame, or evOpen, evEnd
	data []byte
	err  error
}

const (
	evOpen = "\x00open"
	evEnd  = "\x00end"
)

var errSilent = errors.New("the stream brought no heartbeat")

// open starts the stream. Its goroutine only reads and has the watchdog; every
// decision is taken in the loop.
func (c *carrier) open(ctx context.Context) error {
	if c.stream != nil || !c.synced || !c.hasBoard || !c.in.ready(time.Now()) {
		return nil
	}
	client, err := c.client()
	if err != nil {
		return c.failed(ctx, err, &c.in, &c.inErr)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	s := &stream{cancel: cancel, closed: make(chan struct{}), token: c.token, login: c.login}
	c.stream = s
	path := c.path("/stream?document_id=" + url.QueryEscape(c.id))
	dog := time.AfterFunc(silence, func() { cancel(errSilent) })
	c.streams.Go(func() {
		defer dog.Stop()
		tell := func(name string, data []byte, err error) error {
			select {
			case c.events <- event{s, name, data, err}:
				return nil
			case <-s.closed:
				return context.Canceled
			}
		}
		resp, err := client.Subscribe(ctx, path)
		if err == nil {
			if err = tell(evOpen, nil, nil); err == nil {
				err = readFrames(resp.Body, func(name string, data []byte) error {
					if name == "heartbeat" {
						dog.Reset(silence)
					}
					return tell(name, data, nil)
				})
			}
			_ = resp.Body.Close()
		}
		if errors.Is(context.Cause(ctx), errSilent) {
			err = errSilent
		}
		_ = tell(evEnd, nil, err)
	})
	return nil
}

func (c *carrier) closeStream() {
	if c.stream != nil {
		close(c.stream.closed)
		c.stream.cancel(context.Canceled)
		c.stream = nil
	}
}

// handle takes one event of the stream. One of a stream that was closed is
// dropped: after a refusal nothing of it may be written any more.
func (c *carrier) handle(ctx context.Context, ev event) error {
	if ev.from != c.stream {
		return nil
	}
	now := time.Now()
	switch ev.name {
	case evOpen:
		c.stream.opened = now
		c.in.renewed = false // the token is good
		c.heard(&c.inErr)
	case "heartbeat":
		return c.heartbeat(ctx, ev.data, now)
	case "entry":
		return c.receive(ev.data)
	case "reconnect", evEnd:
		opened := c.stream.opened
		c.closeStream()
		c.synced = false
		if !opened.IsZero() && now.Sub(opened) >= beat {
			c.in = backoff{}
		}
		if ev.name == evEnd && !errors.Is(ev.err, io.EOF) {
			// The answer is to the login the stream was opened with.
			c.token, c.login = ev.from.token, ev.from.login
			return c.failed(ctx, ev.err, &c.in, &c.inErr)
		}
		c.in.fail(now, 0) // two that push each other out must not spin
	}
	return nil
}

func (c *carrier) heartbeat(ctx context.Context, data []byte, now time.Time) error {
	var hb heartbeat
	if err := json.Unmarshal(data, &hb); err != nil {
		c.sayOnce("a heartbeat that cannot be read")
		return nil
	}
	// During a rollout the answer may come from a server that names another
	// version than the stream does; then the question is put again later.
	if hb.AcceptsVersion != "" && hb.AcceptsVersion != c.accepts.Version &&
		(hb.AcceptsVersion != c.askedFor || now.Sub(c.askedAt) >= beat) {
		c.askedFor, c.askAccepts = hb.AcceptsVersion, true
	}
	if !c.in.ready(now) {
		return nil // weside asked for a pause, or needs one
	}
	adopt := len(c.unread) > 0
	if hb.Cursor != "" && hb.Cursor != c.cursor {
		gap, err := c.follow(ctx)
		if api.HasType(err, "crew-changes-invalid") { // the cursor is of no use any more
			c.in.fail(now, 0)
			gap, err = true, nil
		}
		if err != nil {
			return c.failed(ctx, err, &c.in, &c.inErr)
		}
		if gap {
			c.synced = false
			return nil
		}
		head, _ := c.board.State["board"].(map[string]any)
		adopt = adopt || !samePtr(strPtr(head["moved_at"]), c.movedAt)
	}
	if adopt {
		if err := c.adopt(); err != nil {
			return err
		}
	}
	if now.Sub(c.stream.opened) >= beat {
		c.in = backoff{}
	}
	c.heard(&c.inErr)
	c.confirmRead()
	return nil
}

// receive writes an entry and only then queues its receipt.
func (c *carrier) receive(data []byte) error {
	id, entry, err := parseEntry(data)
	if err != nil {
		c.sayOnce(err.Error() + " was ignored")
		return nil
	}
	if c.settled[id] || exists(c.files.stoppedEntry(id)) {
		return nil
	}
	if !exists(c.files.entry(id)) {
		entry["document_id"], entry["moved_at"] = c.id, c.movedAt
		if err := ReplaceFile(c.files.entry(id), []byte(mustJSON(entry)), true); err != nil {
			return fmt.Errorf("writing an entry: %w", err)
		}
	}
	c.receipts[id] = true
	return nil
}

// --- out -----------------------------------------------------------------------

func (c *carrier) send(ctx context.Context) error {
	now := time.Now()
	if c.doc == nil || c.accepts == nil || c.askAccepts || now.Sub(c.lastSent) < minGap || !c.out.ready(now) {
		return nil
	}
	b := c.compose(now)
	if b == nil {
		return nil
	}
	client, err := c.client()
	if err != nil {
		return c.failed(ctx, err, &c.out, &c.outErr)
	}
	c.lastSent = now
	if err := client.Post(ctx, c.path("/batches"), b.body, &stored{}); err != nil {
		if b.full {
			c.synced = false // weside may have stored it
		}
		return c.notStored(ctx, b, err, now)
	}
	return c.stored(b)
}

// compose builds the batch that is due, nil for none.
func (c *carrier) compose(now time.Time) *batch {
	if c.view == nil {
		c.view = newView(c.doc, c.accepts, func(name string) {
			c.sayOnce("weside does not take " + name + " yet; it is left out")
		})
	}
	b := &batch{results: []string{}}
	var n news
	silent := c.refused != nil && c.refused.digest == c.view.digest
	v := c.view
	if now.Before(c.heldUntil[fieldReach]) {
		// A held reach makes no batch due and is not confirmed: it goes once the
		// pause ends.
		unheld := *v
		unheld.reach = nil
		v = &unheld
	}
	switch {
	case silent:
		b.full = c.revision == 0
	case c.base != nil:
		n = v.delta(c.base)
		if len(n.items) > maxDeltaItems || len(n.removed) > maxDeltaItems {
			c.base, c.synced = nil, false
			return nil
		}
	case !c.synced:
		return nil
	case now.Sub(c.syncedAt) >= beat: // a full batch stands on a fresh look
		c.synced = false
		return nil
	default:
		n, b.full = v.whole(c.board.State), true
	}
	b.content = n.next
	if b.content != nil {
		b.load = c.load.next(c.view, c.accepts, now)
	}

	answers := c.answers()
	for id := range answers {
		b.results = append(b.results, id)
	}
	b.results = first(b.results, maxAnswers)
	for id := range c.receipts {
		if !c.held[id] {
			b.receipt = append(b.receipt, id)
		}
	}
	b.receipt = first(b.receipt, maxAnswers)
	// A refused answer is told with the next batch, a refused document only by
	// those without it.
	b.tellsRefusal = c.refused != nil && (silent || !c.refused.ofDocument())
	due := n.changed || c.outErr != nil || len(b.results) > 0 || len(b.receipt) > 0 ||
		(b.tellsRefusal && !c.refused.told) || now.Sub(c.lastSent) >= beat
	if !due {
		return nil
	}
	b.body = c.body(b, &n, answers, now)
	return b
}

func (c *carrier) body(b *batch, n *news, answers map[string]answer, now time.Time) map[string]any {
	say := func(name string) { c.sayOnce("weside does not take " + name + " yet; it is left out") }
	body := map[string]any{
		"schema_version": SchemaVersion,
		"document_id":    c.id,
		"revision":       c.revision + 1,
		"after_revision": nil,
		"sent_at":        now.UTC().Format("2006-01-02T15:04:05.000Z"),
		"sources":        map[string]any{},
		"items":          []any{},
		"removed":        []any{},
		"receipts":       []string{},
		"refused":        nil,
	}
	if !b.full {
		body["after_revision"] = c.revision
	}
	if b.content != nil {
		sources := maps.Clone(c.view.sources)
		if b.load != nil {
			body["load"] = b.load.value
			maps.Copy(sources, b.load.sources)
		}
		for field, value := range map[string]json.RawMessage{
			fieldCommands: c.view.commands, fieldReach: c.view.reach, fieldMessageTo: c.view.messageTo,
		} {
			if value != nil && !now.Before(c.heldUntil[field]) {
				body[field] = value
			}
		}
		body["sources"] = sources
		if len(n.items) > 0 {
			body["items"] = n.items
		}
		if len(n.removed) > 0 {
			body["removed"] = n.removed
		}
		if m := c.view.members; m != "" && (b.full || m != c.base.members) {
			body["members"] = json.RawMessage(m)
		}
		if s := c.view.settings; s != "" && (b.full || s != c.base.settings) {
			body["settings"] = json.RawMessage(s)
		}
	}
	if b.receipt != nil {
		body["receipts"] = b.receipt
	}
	results := make([]any, 0, len(b.results))
	for _, id := range b.results {
		results = append(results, c.accepts.nested("results", answers[id].wire(id), say))
	}
	body["results"] = results
	if b.tellsRefusal {
		body["refused"] = map[string]any{"place": c.refused.place, "field": c.refused.field}
	}
	if len(c.accepts.Batch) > 0 {
		body = keep(body, c.accepts.Batch, "batch", say)
	}
	return body
}

// answers reads the results that lie beside their entries.
func (c *carrier) answers() map[string]answer {
	out := map[string]answer{}
	ids, foreign, err := c.files.answered(c.id)
	if err != nil {
		c.sayOnce("the entries' folder cannot be read")
		return out
	}
	for _, id := range ids {
		if c.held[id] || foreign[id] {
			continue
		}
		a, err := c.files.readAnswer(id)
		if err != nil {
			c.sayOnce("the result of entry " + id + " cannot be read")
			continue
		}
		out[id] = a
	}
	return out
}

// stored takes weside's yes.
func (c *carrier) stored(b *batch) error {
	c.revision++
	c.out = backoff{}
	c.hasBoard = true
	at := stamp(time.Now())
	c.board.SentAt, c.dirty = &at, true
	if b.content != nil {
		c.base = b.content
	}
	if c.refused != nil {
		switch {
		case b.tellsRefusal && c.refused.ofDocument():
			c.refused.told = true
		case b.tellsRefusal || b.content != nil:
			c.refused, c.dirty = nil, true
		}
	}
	for _, id := range b.receipt {
		delete(c.receipts, id)
	}
	for _, id := range b.results {
		c.settled[id] = true
		if err := c.files.drop(id); err != nil {
			return fmt.Errorf("deleting a finished entry: %w", err)
		}
	}
	if b.full { // the board is ours, so entries under another id never come back
		entries, err := c.files.heldEntries()
		if err != nil {
			return err
		}
		for _, e := range entries {
			if !e.unread && e.DocumentID != c.id {
				if err := c.files.drop(e.id); err != nil {
					return fmt.Errorf("deleting an entry of another id: %w", err)
				}
			}
		}
	}
	c.heard(&c.outErr)
	return nil
}

func (c *carrier) notStored(ctx context.Context, b *batch, err error, now time.Time) error {
	var answer *api.Error
	switch {
	case api.HasType(err, "crew-resync-required"):
		c.base, c.revision, c.synced = nil, 0, false
		if b.full { // overtaken, or this clock was set back: with a pause that grows
			return c.failed(ctx, err, &c.out, &c.outErr)
		}
		return nil
	case errors.As(err, &answer) && (answer.StatusCode == http.StatusUnprocessableEntity ||
		answer.StatusCode == http.StatusRequestEntityTooLarge):
		c.refuse(b, answer, now)
		return nil
	}
	return c.failed(ctx, err, &c.out, &c.outErr)
}

// refuse notes what weside named of a batch. An answer or a load it does not take
// is held back alone; else the document waits for a change.
func (c *carrier) refuse(b *batch, answer *api.Error, now time.Time) {
	r := &refusal{}
	_ = json.Unmarshal(answer.Extensions["place"], &r.place)
	_ = json.Unmarshal(answer.Extensions["field"], &r.field)
	held := false
	for list, ids := range map[string][]string{"results": b.results, "receipts": b.receipt} {
		if index, ok := answerPlace(r.place, list); ok {
			if i, err := strconv.Atoi(index); err == nil && i >= 0 && i < len(ids) {
				c.held[ids[i]], held = true, true
			}
		}
	}
	ofLoad, field := r.namesLoad(), r.namesLoneField()
	r.alone = ofLoad || field != ""
	carried := b.load != nil // the field held back alone went with this batch
	if field != "" {
		_, carried = b.body[field]
	}
	switch {
	case ofLoad && carried:
		c.load.refused(b.load, c.view, now)
	case field != "" && carried:
		c.heldUntil[field] = now.Add(loadPause)
	case !held && !r.alone:
		r.digest = c.view.digest
	}
	if b.content == nil || r.alone && !carried { // even the bare one: do not insist
		c.out.fail(now, 0)
	}
	c.refused, c.dirty = r, true
	// The answer to this question holds the sending up, so not for a field held back alone.
	c.askAccepts = c.askAccepts || !r.alone
	c.sayOnce(fmt.Sprintf("weside refused a batch for its content: place %s, field %s", mustJSON(r.place), mustJSON(r.field)))
}

// --- answers given at the terminal -------------------------------------------------

const (
	outcomeStands = 24 * time.Hour // of one that nothing else ends
	questionPages = 20
	settleTime    = 30 * time.Second // for all requests of one look, as long as one alone may take
)

// verdict is what became of an answer: an outcome, or stored for outcome "".
type verdict struct {
	outcome
	overtaker string // the answer weside named as the living one
	asked     bool   // whose answer counts was read
}

// wait is an answer's own pause and its last try, by which one weside stumbles
// over goes behind the others.
type wait struct {
	backoff
	tried time.Time
}

func refusedFor(reason string) *verdict {
	return &verdict{outcome: outcome{Outcome: outcomeRefused, Reason: &reason}}
}

// deliver brings at most one of the answers that lie there to its end, within
// settleTime: its requests must not hold the stream up for long. It ends nothing but itself: a
// failure here leaves the batches and the stream alone.
func (c *carrier) deliver(ctx context.Context) {
	lying, outcomes, unusable, err := c.files.readTerminalAnswers()
	if err != nil {
		c.sayOnce("the folder of the terminal's answers cannot be read")
		return
	}
	for _, id := range unusable {
		c.sayOnce("the terminal's answer " + id + " is not whole; it stays and is not sent")
	}
	first := map[string]*given{} // of each question
	for id, g := range lying {
		if o, over := outcomes[id]; over {
			if o == nil {
				c.sayOnce("the outcome of the terminal's answer " + id + " cannot be read; the answer stays and is not sent")
				continue
			}
			c.discard(id)
			continue
		}
		if old := first[g.QuestionKey]; old == nil || g.before(old) {
			first[g.QuestionKey] = g
		}
	}
	c.tidy(lying, outcomes)
	maps.DeleteFunc(c.verdicts, func(id string, _ *verdict) bool { return !exists(c.files.terminalAnswer(id)) })
	maps.DeleteFunc(c.waits, func(id string, _ wait) bool { return !exists(c.files.terminalAnswer(id)) })
	due := slices.SortedFunc(maps.Values(first), func(a, b *given) int {
		if n := c.waits[a.id].tried.Compare(c.waits[b.id].tried); n != 0 {
			return n
		}
		if a.before(b) {
			return -1
		}
		return 1
	})
	for _, g := range due {
		now := time.Now()
		if !c.terminal.ready(now) {
			return
		}
		own := c.waits[g.id]
		if !own.ready(now) {
			continue
		}
		problem, gone := c.loginProblem()
		if problem != nil && !gone {
			return // another account's or in doubt: it may come back
		}
		v := c.verdicts[g.id]
		if v == nil && gone {
			v = refusedFor("signed_out")
		}
		limited, cancel := context.WithTimeout(ctx, settleTime)
		err := c.settle(limited, g, v)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			c.terminal = backoff{}
			return
		}
		var answer *api.Error
		var atLeast time.Duration
		isAnswer := errors.As(err, &answer)
		if isAnswer {
			atLeast = answer.RetryAfter
		}
		if !errors.Is(err, errNotTold) {
			c.sayOnce("an answer given at the terminal waits: " + passing(err).Text)
		}
		own.tried = now
		ofAll := !isAnswer && !errors.Is(err, errNotTold) ||
			isAnswer && (answer.StatusCode == http.StatusUnauthorized || answer.StatusCode == http.StatusTooManyRequests)
		if ofAll {
			c.waits[g.id] = own
			c.terminal.fail(time.Now(), atLeast)
			return
		}
		own.fail(time.Now(), atLeast)
		c.waits[g.id] = own
		return
	}
}

// settle brings one answer to its end, v is nil when weside was not asked yet. An
// error means to try again. What weside said once is not asked again, but for a
// refusal of the login: until the terminal is told, a new one may come. When ctx's
// time is over, only who answered instead stays unsaid; the rest is tried again.
func (c *carrier) settle(ctx context.Context, g *given, v *verdict) error {
	if v == nil {
		var err error
		if v, err = c.post(ctx, g); err != nil {
			return err
		}
		if v.Reason == nil || *v.Reason != "signed_out" && *v.Reason != "second_factor" {
			c.verdicts[g.id] = v
		}
	}
	if v.Outcome == outcomeSuperseded && !v.asked {
		from, err := c.whoseCounts(ctx, g, v.overtaker)
		if err != nil && c.lasting(err) == "" && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return err
		}
		v.AnsweredFrom, v.asked = from, true
	}
	if v.Reason == nil || *v.Reason == "not_taken" { // the others stand in the way of reading too
		// Not to be had for good, it would only keep the verdict from being told.
		if err := c.refreshBoard(ctx); err != nil && c.lasting(err) == "" {
			return err
		}
	}
	if v.Outcome != "" {
		v.At, v.QuestionKey, v.QuestionID, v.CompanionName = stamp(time.Now()), g.QuestionKey, g.QuestionID, g.CompanionName
		if err := ReplaceFile(c.files.outcome(g.id), []byte(mustJSON(v.outcome)), true); err != nil {
			c.sayOnce("the outcome of the terminal's answer " + g.id + " cannot be written")
			return errNotTold
		}
	}
	if !c.discard(g.id) {
		return errNotTold
	}
	c.opts.Log("the terminal's answer " + g.id + ": " + cmp.Or(v.Outcome, "stored"))
	return nil
}

var errNotTold = errors.New("a file could not be written")

// discard deletes an answer that is done. One that cannot be deleted now is met
// again at the next look, with its outcome or its verdict.
func (c *carrier) discard(id string) bool {
	if err := c.files.dropTerminalAnswer(id); err != nil {
		c.sayOnce("the terminal's answer " + id + " cannot be deleted")
		return false
	}
	delete(c.verdicts, id)
	delete(c.waits, id)
	return true
}

// post sends an answer and reads what weside says to it.
func (c *carrier) post(ctx context.Context, g *given) (*verdict, error) {
	var reply struct {
		ClientAnswerID string `json:"client_answer_id"`
		Result         string `json:"result"`
	}
	login := markOf(c.opts.LoginFile)
	err := c.request(func(client *api.Client) error {
		return client.Post(ctx, c.path("/questions/"+url.PathEscape(g.QuestionKey)+"/answers"), g.body(), &reply)
	})
	var answer *api.Error
	errors.As(err, &answer)
	switch {
	case err == nil && reply.ClientAnswerID != g.id:
		return nil, errors.New("an answer that is not to this one") // not weside's word, a proxy's perhaps
	case err == nil && reply.Result == outcomeSuperseded:
		return &verdict{outcome: outcome{Outcome: outcomeSuperseded}}, nil
	case err == nil:
		return &verdict{}, nil
	case api.HasType(err, "crew-answer-overtaken"):
		v := &verdict{outcome: outcome{Outcome: outcomeSuperseded}}
		_ = json.Unmarshal(answer.Extensions["entry_id"], &v.overtaker)
		return v, nil
	case api.HasType(err, "crew-question-changed"):
		return &verdict{outcome: outcome{Outcome: outcomeChanged}}, nil
	case api.HasType(err, "crew-question-not-answerable") && string(answer.Extensions["answerable"]) == `"closed"`:
		return &verdict{outcome: outcome{Outcome: outcomeWithdrawn}}, nil
	}
	reason := c.lasting(err)
	if reason == "" || (reason == "signed_out" || reason == "second_factor") && !markOf(c.opts.LoginFile).same(login) {
		return nil, err // or said of a login that was replaced meanwhile
	}
	return refusedFor(reason), nil
}

// lasting names what no repetition repairs, "" for what one may.
func (c *carrier) lasting(err error) string {
	var answer *api.Error
	switch {
	case errors.Is(err, auth.ErrLoginRequired):
		return "signed_out"
	case api.IsSecondFactorRefusal(err):
		return "second_factor"
	case api.HasType(err, "circle-not-found", "crew-default-circle"):
		return "no_circle"
	case !errors.As(err, &answer), !strings.Contains(answer.Type, "/errors/"), // a proxy's
		answer.StatusCode < 400, answer.StatusCode >= 500,
		api.HasType(err, "mfa-required"): // the factor could not be read
		return ""
	}
	switch answer.StatusCode {
	case http.StatusUnauthorized, http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return ""
	}
	return "not_taken"
}

// request does one request with the login of now. A 401 is met with a renewed
// token at the next try. Only a renewal that is refused says that the login is
// gone: an answer thrown away does not come back when weside takes the login again.
func (c *carrier) request(do func(*api.Client) error) error {
	client, err := c.connect()
	if err != nil {
		return err
	}
	err = do(client)
	var answer *api.Error
	if errors.As(err, &answer) && answer.StatusCode == http.StatusUnauthorized {
		if renewal := c.opts.Renew(client.Token); renewal != nil {
			return renewal
		}
	}
	return err
}

// whoseCounts reads where the answer came from that counts instead of ours, nil
// when weside no longer says it.
func (c *carrier) whoseCounts(ctx context.Context, g *given, overtaker string) (*string, error) {
	path := c.path("/questions")
	for range questionPages {
		var page questionsPage
		if err := c.request(func(client *api.Client) error { return client.Get(ctx, path, &page) }); err != nil {
			return nil, err
		}
		for _, q := range page.Questions {
			if q.Key == g.QuestionKey {
				return q.counting(g.id, overtaker), nil
			}
		}
		if page.ClosedBefore == "" {
			break
		}
		path = c.path("/questions?closed_before=" + url.QueryEscape(page.ClosedBefore))
	}
	return nil, nil
}

// refreshBoard writes the board's state of now into the board file. Our place in
// the log stays where it is: the rows behind it are applied once more by follow,
// which also has to see a move in them. So the board's head is not adopted here:
// c.movedAt stays the old one until follow or sync stops the entries of before.
func (c *carrier) refreshBoard(ctx context.Context) error {
	var state map[string]any
	if err := c.request(func(client *api.Client) error { return client.Get(ctx, c.path("/state"), &state) }); err != nil {
		return err
	}
	if state == nil {
		return errors.New("an empty state")
	}
	c.board.State = state
	c.confirmRead()
	if err := c.publish(); err != nil || c.dirty {
		c.dirty = true // Run writes it again, and ends if that fails
		return errNotTold
	}
	return nil
}

// tidy removes the outcomes that are over. One the person cannot have seen yet
// stands: an answer given before it was written does not end it, nor does a
// question that is closed already. An at that cannot be read counts as long ago;
// only the carrier writes it.
func (c *carrier) tidy(lying map[string]*given, outcomes map[string]*outcome) {
	for id, o := range outcomes {
		if o == nil {
			continue
		}
		at, _ := time.Parse(time.RFC3339, o.At)
		over := time.Since(at) >= outcomeStands
		if o.untilAnswered() {
			over = over && c.board.State != nil && c.questionState(o.QuestionKey) != "open"
			for other, g := range lying {
				over = over || other != id && g.QuestionKey == o.QuestionKey && g.answeredAt().After(at)
			}
		}
		if over {
			c.dropOutcome(id)
		}
	}
}

// dropOutcome waits for the answer to go first: without its outcome it would be
// sent.
func (c *carrier) dropOutcome(id string) {
	if exists(c.files.terminalAnswer(id)) {
		return
	}
	if err := os.Remove(c.files.outcome(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		c.sayOnce("an outcome that is over cannot be deleted")
	}
}

// questionState is a question's state on the board as last read, "" for one that
// is not on it.
func (c *carrier) questionState(key string) string {
	for _, it := range objects(c.board.State["items"]) {
		if it["kind"] == "question" && it["key"] == key {
			facts, _ := it["facts"].(map[string]any)
			return str(facts["state"])
		}
	}
	return ""
}

// --- trouble ---------------------------------------------------------------------

// failed places an error: one that ends the sending, or one that is tried
// again after a growing pause. It returns an error only when a file could not
// be written.
func (c *carrier) failed(ctx context.Context, err error, pause *backoff, reason **Reason) error {
	if ctx.Err() != nil {
		return nil
	}
	now := time.Now()
	var answer *api.Error
	var login loginError
	isAnswer := errors.As(err, &answer)
	switch {
	case errors.As(err, &login):
		return c.haltLogin(login.reason)
	case errors.Is(err, auth.ErrLoginRequired):
		return c.halt(&Reason{Code: ReasonLogin, Text: loginGone})
	case api.IsSecondFactorRefusal(err):
		return c.halt(&Reason{Code: ReasonSecondFactor, Text: "the account's second factor does not let this CLI in"})
	case api.HasType(err, "circle-not-found"):
		return c.halt(&Reason{Code: ReasonNoCircle, Text: "there is no such circle of this account"})
	case api.HasType(err, "crew-default-circle"):
		return c.halt(&Reason{Code: ReasonNoCircle, Text: "the default circle takes no board; choose a circle of its own"})
	case api.HasType(err, "crew-other-machine"):
		return c.boardElsewhere(answer)
	case api.HasType(err, "crew-no-board"):
		// Gone, or never opened: the next full batch opens it.
		c.base, c.revision, c.synced, c.hasBoard = nil, 0, false, false
		pause.fail(now, 0)
		return nil
	case isAnswer && answer.StatusCode == http.StatusUnauthorized:
		// The token had time left. Whether the login is gone only a renewal tells.
		if pause.renewed {
			return c.halt(&Reason{Code: ReasonLogin, Text: "weside rejects the login; run: weside auth login"})
		}
		if err := c.opts.Renew(c.token); err != nil {
			return c.failed(ctx, err, pause, reason)
		}
		pause.renewed = true
		pause.fail(now, 0)
		return nil
	}
	var atLeast time.Duration
	if isAnswer {
		atLeast = answer.RetryAfter
	}
	pause.fail(now, atLeast)
	c.setReason(reason, passing(err))
	return nil
}

// passing names a trouble that goes by itself.
func passing(err error) *Reason {
	var answer *api.Error
	var transport *url.Error
	var timeout net.Error
	var dial *net.OpError
	switch {
	case errors.As(err, &answer):
		return &Reason{Code: ReasonServer, Text: fmt.Sprintf("weside answered %d; trying again", answer.StatusCode)}
	case errors.As(err, &dial) && dial.Op == "dial":
		return &Reason{Code: ReasonNetwork, Text: "weside cannot be reached; trying again"}
	case errors.Is(err, errSilent), errors.As(err, &timeout) && timeout.Timeout():
		return &Reason{Code: ReasonNoAnswer, Text: "weside does not answer; trying again"}
	case errors.As(err, &transport), errors.Is(err, io.ErrUnexpectedEOF), errors.As(err, &timeout):
		return &Reason{Code: ReasonNetwork, Text: "weside cannot be reached; trying again"}
	}
	return &Reason{Code: ReasonServer, Text: "weside gave no usable answer; trying again"}
}

// boardElsewhere: another machine has the board. weside has ended every entry
// it gave us, so none without a result may be applied any more.
func (c *carrier) boardElsewhere(answer *api.Error) error {
	r := &Reason{Code: ReasonOtherMachine}
	_ = json.Unmarshal(answer.Extensions["moved_at"], &r.MovedAt)
	verb := "weside crew move " + strconv.Itoa(c.opts.Circle)
	if at, err := time.Parse(time.RFC3339, deref(r.MovedAt)); err == nil {
		r.Text = "the board has been on another machine since " + at.UTC().Format("2006-01-02 15:04 UTC") + "; bring it here with: " + verb
	} else {
		r.Text = "the board belongs to another machine; bring it here with: " + verb
	}
	entries, err := c.files.heldEntries()
	if err != nil {
		return err
	}
	ids := []string{}
	for _, e := range entries {
		ids = append(ids, e.id)
	}
	if err := c.halt(r); err != nil {
		return err
	}
	return c.stopAll(ids)
}

// stopAll stops the entries without a result. One that cannot be read holds no
// other up and is tried again at the next look.
func (c *carrier) stopAll(ids []string) error {
	c.unstopped = nil
	for _, id := range ids {
		if exists(c.files.result(id)) {
			continue
		}
		switch err := c.stopEntry(id); {
		case errors.Is(err, errUnread):
			c.unstopped = append(c.unstopped, id)
			c.sayOnce("the file of entry " + id + " cannot be read; it stays and is looked at again")
		case err != nil:
			return err
		}
	}
	return nil
}

// haltLogin ends the sending until loginProblem has none.
func (c *carrier) haltLogin(r *Reason) error {
	err := c.halt(r)
	c.loginWrong = true
	return err
}

// halt ends the sending until released.
func (c *carrier) halt(r *Reason) error {
	c.restart()
	c.final, c.loginWrong, c.inErr, c.outErr = r, false, nil, nil
	c.sayReason(r)
	return nil
}

func (c *carrier) setReason(reason **Reason, r *Reason) {
	*reason = r
	c.sayReason(r)
}

func (c *carrier) sayReason(r *Reason) {
	c.dirty = true
	if r.Text != c.saidReason {
		c.saidReason = r.Text
		c.opts.Log(r.Text)
	}
}

// heard clears one direction's trouble after an answer.
func (c *carrier) heard(reason **Reason) {
	if *reason != nil {
		*reason, c.dirty = nil, true
	}
	if c.saidReason != "" && c.inErr == nil && c.outErr == nil && c.revision > 0 {
		c.saidReason = ""
		c.opts.Log("in contact with weside again")
	}
}

func (c *carrier) sayOnce(line string) {
	if !c.told[line] {
		c.told[line] = true
		c.opts.Log(line)
	}
}

// publish writes the board file when something in it changed.
func (c *carrier) publish() error {
	if !c.dirty {
		return nil
	}
	c.dirty = false
	c.board.Reachable, c.board.Reason = true, nil
	for _, r := range []*Reason{c.final, c.outErr, c.inErr} {
		if r != nil {
			c.board.Reachable, c.board.Reason = false, r
			break
		}
	}
	if c.noDocument && c.final == nil {
		c.board.Reachable = false
		c.board.Reason = &Reason{Code: ReasonNoDocument, Text: "there is no crew document for this circle; nothing is sent or received"}
	}
	if c.board.Reachable {
		switch {
		case c.docProblem != nil:
			c.board.Reason = c.docProblem
		case c.refused != nil && !c.refused.alone:
			c.board.Reason = &Reason{Code: ReasonRefused, Text: "weside refused the document for its content"}
		}
	}
	if err := c.board.write(c.files.board()); err != nil && !errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("writing the board file: %w", err)
	} else if err != nil {
		// Windows refuses to replace a file while the terminal reads it.
		c.dirty = true
	}
	return nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
