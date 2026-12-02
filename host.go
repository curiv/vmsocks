package main

import (
	"crypto/rand"
	"encoding/binary"
	"flag"
	"io"
	"log"
	"net"
	"strconv"
	"sync"
	"time"
)

type hostState struct {
	mu  sync.Mutex
	cur *session
}

func (h *hostState) set(s *session) {
	h.mu.Lock()
	h.cur = s
	h.mu.Unlock()
}

// get возвращает рабочую сессию (гость ответил на HELLO) или nil.
func (h *hostState) get() *session {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cur != nil && h.cur.up.Load() && !h.cur.isDead() {
		return h.cur
	}
	return nil
}

func randSid() uint32 {
	var b [4]byte
	for {
		rand.Read(b[:])
		if v := binary.BigEndian.Uint32(b[:]); v != 0 {
			return v
		}
	}
}

func hostMain(args []string) {
	fs := flag.NewFlagSet("host", flag.ExitOnError)
	linkSpec := fs.String("link", "unix:/tmp/vmsocks.sock", "канал к гостю: unix:/path (сокет chardev QEMU), tcp:host:port, unixl:/path (слушать), либо путь к char-устройству")
	listen := fs.String("listen", "127.0.0.1:1080", "адрес SOCKS5-сервера")
	fs.Parse(args)

	host, _, err := net.SplitHostPort(*listen)
	if err != nil {
		log.Fatalf("bad -listen: %v", err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		log.Printf("ВНИМАНИЕ: SOCKS5 без аутентификации слушает не на loopback (%s)", *listen)
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("SOCKS5 слушает на %s, канал к гостю: %s", *listen, *linkSpec)

	hs := &hostState{}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				log.Fatal(err)
			}
			go handleSocks(c, hs)
		}
	}()

	for {
		conn, err := openLink(*linkSpec)
		if err != nil {
			vlog("канал недоступен: %v", err)
			time.Sleep(2 * time.Second)
			continue
		}
		log.Printf("канал открыт")
		serveHostLink(conn, hs)
		log.Printf("канал закрыт")
		time.Sleep(time.Second)
	}
}

func serveHostLink(conn io.ReadWriteCloser, hs *hostState) {
	defer conn.Close()
	lk := newLink(conn)
	fr := newFrameReader(conn)

	var mu sync.Mutex
	var s *session
	var lastHello time.Time
	fresh := func(why string) { // под mu
		if s != nil {
			s.kill()
		}
		s = newSession(lk, randSid(), nil)
		hs.set(s)
		vlog("новая сессия %08x (%s)", s.sid, why)
		lk.ctl(s.sid, tHello)
		lastHello = time.Now()
	}
	mu.Lock()
	fresh("старт канала")
	mu.Unlock()

	stop := make(chan struct{})
	defer close(stop)
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
			}
			mu.Lock()
			now := time.Now()
			switch {
			case !s.up.Load():
				if now.Sub(lastHello) >= 3*time.Second {
					lk.ctl(s.sid, tHello)
					lastHello = now
				}
			case now.Sub(time.Unix(0, s.lastRx.Load())) > 15*time.Second:
				log.Printf("гость молчит >15с, сбрасываю сессию")
				fresh("тайм-аут гостя")
			case now.Sub(time.Unix(0, s.lastTx.Load())) >= 5*time.Second:
				go s.send(tPing, 0, nil)
			}
			mu.Unlock()
		}
	}()

	for {
		h, p, err := fr.next()
		if err != nil {
			mu.Lock()
			s.kill()
			mu.Unlock()
			return
		}
		if len(p) < 5 {
			continue
		}
		typ, id, data := p[0], binary.BigEndian.Uint32(p[1:]), p[5:]
		mu.Lock()
		switch {
		case typ == tGuestHello:
			fresh("запрос гостя")
		case h.sid != s.sid:
			// кадр от старой сессии
		case typ == tAck:
			if !s.up.Swap(true) {
				log.Printf("гость подключён (сессия %08x)", s.sid)
			}
			s.lastRx.Store(time.Now().UnixNano())
		case isDataType(typ):
			if !s.up.Load() {
				break
			}
			if h.seq != s.seqIn+1 {
				log.Printf("рассинхронизация (получен seq %d, ждали %d) — новая сессия", h.seq, s.seqIn+1)
				fresh("рассинхронизация")
				break
			}
			s.seqIn++
			s.lastRx.Store(time.Now().UnixNano())
			s.handle(typ, id, data)
		}
		mu.Unlock()
	}
}

// ---- SOCKS5 ----

func socksReply(c net.Conn, rep byte) {
	c.Write([]byte{5, rep, 0, 1, 0, 0, 0, 0, 0, 0})
}

func handleSocks(c net.Conn, hs *hostState) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(30 * time.Second))
	buf := make([]byte, 262)
	if _, err := io.ReadFull(c, buf[:2]); err != nil || buf[0] != 5 {
		return
	}
	nm := int(buf[1])
	if _, err := io.ReadFull(c, buf[:nm]); err != nil {
		return
	}
	noauth := false
	for _, m := range buf[:nm] {
		if m == 0 {
			noauth = true
		}
	}
	if !noauth {
		c.Write([]byte{5, 0xFF})
		return
	}
	c.Write([]byte{5, 0})
	if _, err := io.ReadFull(c, buf[:4]); err != nil || buf[0] != 5 {
		return
	}
	cmd, atyp := buf[1], buf[3]
	var hostName string
	switch atyp {
	case 1:
		if _, err := io.ReadFull(c, buf[:4]); err != nil {
			return
		}
		hostName = net.IP(append([]byte(nil), buf[:4]...)).String()
	case 3:
		if _, err := io.ReadFull(c, buf[:1]); err != nil {
			return
		}
		l := int(buf[0])
		if _, err := io.ReadFull(c, buf[:l]); err != nil {
			return
		}
		hostName = string(buf[:l])
	case 4:
		if _, err := io.ReadFull(c, buf[:16]); err != nil {
			return
		}
		hostName = net.IP(append([]byte(nil), buf[:16]...)).String()
	default:
		socksReply(c, 8)
		return
	}
	if _, err := io.ReadFull(c, buf[:2]); err != nil {
		return
	}
	port := int(binary.BigEndian.Uint16(buf[:2]))
	if cmd != 1 {
		socksReply(c, 7) // поддерживается только CONNECT
		return
	}
	target := net.JoinHostPort(hostName, strconv.Itoa(port))
	s := hs.get()
	if s == nil {
		vlog("%s -> %s: гость недоступен", c.RemoteAddr(), target)
		socksReply(c, 3)
		return
	}
	st, rep := s.open(target)
	if rep != 0 {
		vlog("%s -> %s: отказ (REP=%d)", c.RemoteAddr(), target, rep)
		socksReply(c, rep)
		return
	}
	vlog("%s -> %s: ok", c.RemoteAddr(), target)
	socksReply(c, 0)
	c.SetDeadline(time.Time{})
	relay(c, st)
}

var verbose bool

func vlog(f string, a ...any) {
	if verbose {
		log.Printf(f, a...)
	}
}
