package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	tHello      byte = iota + 1 // host→guest: начать сессию (sid в заголовке)
	tAck                        // guest→host: сессия принята
	tGuestHello                 // guest→host: «я (пере)запустился, начни новую сессию»
	tOpen                       // host→guest: открыть поток, data = "host:port"
	tOpenRes                    // guest→host: data[0] = SOCKS5 REP (0 = успех)
	tData
	tFin // half-close
	tRst
	tWin // data = u32 прирост окна
	tPing
	tPong
)

func isDataType(t byte) bool { return t >= tOpen && t <= tPong }

const winSize = 256 << 10

var (
	errDead  = errors.New("vmsocks: session closed")
	errReset = errors.New("vmsocks: stream reset")
)

func u32(n int) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, uint32(n))
	return b
}

type session struct {
	lk     *link
	sid    uint32
	seqOut uint32 // под lk.wmu
	seqIn  uint32 // только горутина-читатель

	mu      sync.Mutex
	streams map[uint32]*stream
	nextID  uint32

	dead     chan struct{}
	deadOnce sync.Once
	up       atomic.Bool
	lastRx   atomic.Int64
	lastTx   atomic.Int64

	accept func(*stream, string) // только guest
}

func newSession(lk *link, sid uint32, accept func(*stream, string)) *session {
	s := &session{lk: lk, sid: sid, streams: map[uint32]*stream{}, dead: make(chan struct{}), accept: accept}
	now := time.Now().UnixNano()
	s.lastRx.Store(now)
	s.lastTx.Store(now)
	return s
}

func (s *session) isDead() bool {
	select {
	case <-s.dead:
		return true
	default:
		return false
	}
}

func (s *session) kill() {
	s.deadOnce.Do(func() {
		close(s.dead)
		s.mu.Lock()
		sts := s.streams
		s.streams = map[uint32]*stream{}
		s.mu.Unlock()
		for _, st := range sts {
			st.abort(errDead)
		}
	})
}

func (s *session) send(typ byte, id uint32, data []byte) error {
	if s.isDead() {
		return errDead
	}
	s.lk.wmu.Lock()
	s.seqOut++
	err := s.lk.putLocked(s.sid, s.seqOut, typ, id, data)
	s.lk.wmu.Unlock()
	if err != nil {
		s.kill()
		return err
	}
	s.lastTx.Store(time.Now().UnixNano())
	return nil
}

func (s *session) get(id uint32) *stream {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streams[id]
}

func (s *session) drop(id uint32) {
	s.mu.Lock()
	delete(s.streams, id)
	s.mu.Unlock()
}

func (s *session) newStream(id uint32) *stream {
	st := &stream{s: s, id: id, credit: winSize, openRes: make(chan byte, 1)}
	st.cv = sync.NewCond(&st.mu)
	s.mu.Lock()
	s.streams[id] = st
	s.mu.Unlock()
	return st
}

// handle вызывается из горутины-читателя; не должен блокироваться на записи в канал.
func (s *session) handle(typ byte, id uint32, data []byte) {
	switch typ {
	case tOpen:
		if s.accept != nil {
			st := s.newStream(id)
			go s.accept(st, string(data))
		}
	case tOpenRes:
		if st := s.get(id); st != nil && len(data) > 0 {
			select {
			case st.openRes <- data[0]:
			default:
			}
		}
	case tData:
		if st := s.get(id); st != nil {
			st.push(data)
		}
	case tFin:
		if st := s.get(id); st != nil {
			st.finIn()
		}
	case tRst:
		if st := s.get(id); st != nil {
			st.abort(errReset)
			s.drop(id)
		}
	case tWin:
		if st := s.get(id); st != nil && len(data) >= 4 {
			st.addCredit(binary.BigEndian.Uint32(data))
		}
	case tPing:
		go s.send(tPong, 0, nil)
	}
}

// open — со стороны host: открыть поток к target внутри гостя.
func (s *session) open(target string) (*stream, byte) {
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	s.mu.Unlock()
	st := s.newStream(id)
	if err := s.send(tOpen, id, []byte(target)); err != nil {
		s.drop(id)
		return nil, 1
	}
	t := time.NewTimer(20 * time.Second)
	defer t.Stop()
	select {
	case rep := <-st.openRes:
		if rep != 0 {
			s.drop(id)
			return nil, rep
		}
		return st, 0
	case <-t.C:
		st.Reset()
		return nil, 6
	case <-s.dead:
		return nil, 1
	}
}

// ---- stream ----

type stream struct {
	s  *session
	id uint32

	mu       sync.Mutex
	cv       *sync.Cond
	rbuf     bytes.Buffer
	rfin     bool
	wfin     bool
	finished bool
	err      error
	credit   int
	consumed int
	openRes  chan byte
}

func (st *stream) push(b []byte) {
	st.mu.Lock()
	if st.err == nil {
		st.rbuf.Write(b)
	}
	st.cv.Broadcast()
	st.mu.Unlock()
}

func (st *stream) finIn() {
	st.mu.Lock()
	st.rfin = true
	st.cv.Broadcast()
	st.mu.Unlock()
	st.maybeDone()
}

func (st *stream) addCredit(n uint32) {
	st.mu.Lock()
	st.credit += int(n)
	st.cv.Broadcast()
	st.mu.Unlock()
}

func (st *stream) abort(err error) {
	st.mu.Lock()
	if st.err == nil {
		st.err = err
	}
	st.cv.Broadcast()
	st.mu.Unlock()
}

func (st *stream) maybeDone() {
	st.mu.Lock()
	done := st.rfin && st.wfin
	if done {
		st.finished = true
	}
	st.mu.Unlock()
	if done {
		st.s.drop(st.id)
	}
}

func (st *stream) Read(p []byte) (int, error) {
	st.mu.Lock()
	for st.rbuf.Len() == 0 && !st.rfin && st.err == nil {
		st.cv.Wait()
	}
	if st.err != nil {
		e := st.err
		st.mu.Unlock()
		return 0, e
	}
	if st.rbuf.Len() > 0 {
		n, _ := st.rbuf.Read(p)
		st.consumed += n
		upd := 0
		if st.consumed >= winSize/4 {
			upd, st.consumed = st.consumed, 0
		}
		st.mu.Unlock()
		if upd > 0 {
			st.s.send(tWin, st.id, u32(upd))
		}
		return n, nil
	}
	st.mu.Unlock()
	return 0, io.EOF
}

func (st *stream) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		st.mu.Lock()
		for st.credit <= 0 && st.err == nil && !st.wfin {
			st.cv.Wait()
		}
		if st.err != nil {
			e := st.err
			st.mu.Unlock()
			return total, e
		}
		if st.wfin {
			st.mu.Unlock()
			return total, io.ErrClosedPipe
		}
		n := min(len(p), st.credit, maxData)
		st.credit -= n
		st.mu.Unlock()
		if err := st.s.send(tData, st.id, p[:n]); err != nil {
			return total, err
		}
		total += n
		p = p[n:]
	}
	return total, nil
}

func (st *stream) CloseWrite() error {
	st.mu.Lock()
	if st.wfin || st.err != nil {
		st.mu.Unlock()
		return nil
	}
	st.wfin = true
	st.cv.Broadcast()
	st.mu.Unlock()
	err := st.s.send(tFin, st.id, nil)
	st.maybeDone()
	return err
}

func (st *stream) Reset() {
	st.mu.Lock()
	skip := st.finished || st.err != nil
	if st.err == nil {
		st.err = errReset
	}
	st.cv.Broadcast()
	st.mu.Unlock()
	if !skip {
		st.s.send(tRst, st.id, nil)
	}
	st.s.drop(st.id)
}

// relay гоняет данные между TCP-соединением и потоком в обе стороны.
func relay(c net.Conn, st *stream) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if _, err := io.Copy(st, c); err != nil {
			c.Close()
			st.Reset()
		} else {
			st.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := io.Copy(c, st); err != nil {
			c.Close()
			st.Reset()
		} else if tc, ok := c.(*net.TCPConn); ok {
			tc.CloseWrite()
		} else {
			c.Close()
		}
	}()
	wg.Wait()
	c.Close()
}
