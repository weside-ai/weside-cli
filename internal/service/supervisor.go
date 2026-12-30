//go:build linux || darwin

package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/weside-ai/weside-cli/internal/crew"
)

// ExitUnusable is how the registered command says that what it stands for is
// missing or too old.
const ExitUnusable = 78

// exitNotStarted stands for a program that could not be started.
const exitNotStarted = -2

// timing is what the tests make shorter.
type timing struct {
	tick     time.Duration
	grace    time.Duration // from TERM to KILL
	fresh    time.Duration // a document older than this has no writer any more
	firstGap time.Duration // after a failure, doubled up to lastGap
	lastGap  time.Duration
	steady   time.Duration // a run this long was no failed start
	ask      time.Duration // between two questions to a new program
}

var usual = timing{
	tick: time.Second, grace: 10 * time.Second, fresh: 5 * time.Minute,
	firstGap: 10 * time.Second, lastGap: 240 * time.Second, steady: time.Minute, ask: 10 * time.Second,
}

// state is service.state.json: what runs, for `status` and for the next service.
type state struct {
	SchemaVersion int          `json:"schema_version"`
	Version       string       `json:"version"`
	Service       process      `json:"service"`
	Children      []childState `json:"children"`
}

type childState struct {
	Folder  string    `json:"folder"`
	Circle  int       `json:"circle"` // 0: the collector
	Process process   `json:"process"`
	Began   time.Time `json:"began"`
	EndedAt time.Time `json:"ended_at"`
	Code    int       `json:"code"` // of the last end
	Fails   int       `json:"fails"`
	NextTry time.Time `json:"next_try"`
}

func (s *Service) readState() state {
	var st state
	if err := readJSON(s.stateFile(), &st); err != nil || st.SchemaVersion != schemaVersion {
		return state{}
	}
	return st
}

// slot is one program that is to run: the collector of a crew or a carrier.
type slot struct {
	childState
	name   string
	argv   []string
	child  *child
	ending bool // by us
}

type crewRun struct {
	Crew
	env       []string
	collector *slot
	carriers  map[int]*slot
	unusable  bool // the collector said so; until its next start no carrier begins
}

type ending struct {
	slot *slot
	code int
}

type supervisor struct {
	service *Service
	timing  timing
	program string
	crews   []*crewRun
	log     *logFile
	ends    chan ending
	dirty   bool
	over    bool // every child is gone

	registration *crew.Watched
	binary       *crew.Watched
	replace      bool // the program's file changed
	askAt        time.Time
}

// newSupervisor takes the registration together with its watch, begun before it
// was read: a stop given in between is then seen as a change.
func newSupervisor(s *Service, r *registration, watch *crew.Watched, log *logFile) *supervisor {
	v := &supervisor{
		service: s, timing: s.timing, program: r.Program, log: log, ends: make(chan ending, 16), dirty: true,
		registration: watch, binary: crew.Watch(r.Program),
	}
	for i := range r.Crews {
		c := &r.Crews[i]
		v.crews = append(v.crews, &crewRun{
			Crew: *c, env: c.environment(s.Home), carriers: map[int]*slot{},
			collector: &slot{name: "collector", argv: c.Command, childState: childState{Folder: c.Folder}},
		})
	}
	return v
}

// run supervises until ctx ends or the registration says stop. It reports true
// when a new program is to take over. Either way every child is gone.
func (v *supervisor) run(ctx context.Context) (replace bool) {
	defer v.endAll()
	ticker := time.NewTicker(v.timing.tick)
	defer ticker.Stop()
	for {
		if v.registration.Changed() || !v.registration.There() {
			if r, err := v.service.load(); err != nil || r.Stopped {
				v.log.line("service", "stopped, or the registration is gone; ending")
				return false
			}
		}
		if v.newProgram(ctx) {
			return true
		}
		if !v.replace {
			for _, c := range v.crews {
				v.look(c)
			}
		}
		v.writeState()
		select {
		case <-ctx.Done():
			v.log.line("service", "ending")
			return false
		case e := <-v.ends:
			v.ended(e)
		case <-ticker.C:
		}
	}
}

// newProgram reports whether another program took this one's place and answers.
// Until it does the children stay as they are and none begins.
func (v *supervisor) newProgram(ctx context.Context) bool {
	if v.binary.Changed() {
		v.replace, v.askAt = true, time.Time{}
	}
	now := time.Now()
	if !v.replace || now.Before(v.askAt) {
		return false
	}
	version := v.service.versionOf(ctx, v.program)
	if version == "" {
		v.askAt = now.Add(v.timing.ask)
		v.log.line("service", "the installed CLI changed and does not answer yet")
		return false
	}
	v.log.line("service", "the installed CLI changed, going on with "+version)
	return true
}

func (v *supervisor) look(c *crewRun) {
	now := time.Now()
	if col := c.collector; col.child == nil && !now.Before(col.NextTry) {
		c.unusable = false
		v.start(c, col)
	}
	documents, err := crew.Documents(c.StateDir)
	if err != nil {
		documents = nil // no document can be told to be fresh
	}
	fresh := map[int]time.Time{}
	for _, d := range documents {
		if age := now.Sub(d.WrittenAt); age.Abs() < v.timing.fresh {
			fresh[d.Circle] = d.WrittenAt
		}
	}
	for circle, carrier := range c.carriers {
		if _, ok := fresh[circle]; !ok && carrier.child != nil && !carrier.ending {
			v.log.line(carrier.name, "its document is not written any more; ending it")
			v.end(carrier)
		}
	}
	for circle, at := range fresh {
		carrier := c.carriers[circle]
		if carrier == nil {
			id := strconv.Itoa(circle)
			carrier = &slot{
				name: "circle " + id, childState: childState{Folder: c.Folder, Circle: circle},
				argv: []string{
					v.program, "--api-url", c.APIURL, "crew", "serve", id, "--state-dir", c.StateDir, "--account", c.Account,
				},
			}
			c.carriers[circle] = carrier
		}
		if carrier.child == nil && !now.Before(carrier.NextTry) && !c.unusable &&
			!c.collector.Began.IsZero() && at.After(c.collector.Began) {
			v.start(c, carrier)
		}
	}
}

func (v *supervisor) start(c *crewRun, s *slot) {
	v.dirty = true
	s.Began, s.ending = time.Now(), false
	// A carrier must not send on without the service. The collector may have
	// started others: without it nobody could tell any more that its group is
	// ours, so it is left to the next service, which ends the whole group.
	bound := s != c.collector
	out := &lines{log: v.log, who: s.name}
	started, err := startChild(s.argv, c.env, v.service.Home, bound, out, v.timing.grace,
		func(code int) { out.flush(); v.ends <- ending{s, code} })
	if err != nil {
		v.log.line(s.name, "cannot be started: "+err.Error())
		code := exitNotStarted
		if s == c.collector && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, exec.ErrNotFound)) {
			code = ExitUnusable
		}
		v.ended(ending{s, code})
		return
	}
	s.child, s.Process = started, started.process
	v.writeState() // the next service has to find it
}

// ended sets the pause before the next start.
func (v *supervisor) ended(e ending) {
	s, now := e.slot, time.Now()
	v.dirty = true
	s.child, s.Process, s.EndedAt, s.Code = nil, process{}, now, e.code
	switch {
	case s.ending:
		s.Fails, s.NextTry = 0, now
	case e.code == 0: // at once, but a program that always ends early must not spin
		s.Fails, s.NextTry = 0, now
		if next := s.Began.Add(v.timing.firstGap); next.After(now) {
			s.NextTry = next
		}
	default:
		if now.Sub(s.Began) >= v.timing.steady {
			s.Fails = 0
		}
		pause := v.timing.firstGap
		for range min(s.Fails, 10) {
			pause *= 2
		}
		s.Fails++
		s.NextTry = now.Add(min(pause, v.timing.lastGap))
	}
	if !s.ending {
		v.log.line(s.name, fmt.Sprintf("ended with %d, next start in %s", e.code, s.NextTry.Sub(now).Round(time.Second)))
	}
	if e.code == ExitUnusable && s.Circle == 0 {
		for _, c := range v.crews {
			if c.collector != s {
				continue
			}
			c.unusable = true
			for _, carrier := range c.carriers {
				if carrier.child != nil && !carrier.ending {
					v.end(carrier)
				}
			}
		}
	}
}

// end ends a child beside the loop; ended follows.
func (v *supervisor) end(s *slot) {
	s.ending = true
	go s.child.end(v.timing.grace)
}

func (v *supervisor) endAll() {
	var all sync.WaitGroup
	for _, c := range v.crews {
		slots := []*slot{c.collector}
		for _, carrier := range c.carriers {
			slots = append(slots, carrier)
		}
		for _, s := range slots {
			if running := s.child; running != nil { // the loop below clears the slot
				all.Go(func() { running.end(v.timing.grace) })
			}
		}
	}
	gone := make(chan struct{})
	go func() { all.Wait(); close(gone) }()
	for {
		select {
		case e := <-v.ends:
			e.slot.child, e.slot.Process = nil, process{}
		case <-gone:
			for _, c := range v.crews {
				c.collector.Process = process{}
				for _, carrier := range c.carriers {
					carrier.Process = process{}
				}
			}
			v.dirty, v.over = true, true
			v.writeState()
			return
		}
	}
}

func (v *supervisor) writeState() {
	if !v.dirty {
		return
	}
	st := state{SchemaVersion: schemaVersion, Version: v.service.Version}
	if !v.over {
		st.Service = v.service.self
	}
	for _, c := range v.crews {
		st.Children = append(st.Children, c.collector.childState)
		for _, carrier := range c.carriers {
			st.Children = append(st.Children, carrier.childState)
		}
	}
	if err := writeJSON(v.service.stateFile(), st); err != nil {
		v.log.line("service", "its state cannot be written: "+err.Error())
		return // dirty: tried again
	}
	v.dirty = false
}
