package main

import (
	"encoding/binary"
	"errors"
	"flag"
	"io"
	"log"
	"net"
	"runtime"
	"time"
)

func guestMain(args []string) {
	fs := flag.NewFlagSet("guest", flag.ExitOnError)
	def := "/dev/virtio-ports/org.vmsocks.0"
	if runtime.GOOS == "windows" {
		def = `\\.\Global\org.vmsocks.0`
	}
	port := fs.String("port", def, "канал к хосту: virtio-порт, COM1, unix:/path, tcp:host:port")
	fs.Parse(args)

	log.Printf("гостевой агент (сборка 3), порт: %s", *port)
	for {
		p, err := openLink(*port)
		if err != nil {
			vlog("порт недоступен: %v", err)
			time.Sleep(2 * time.Second)
			continue
		}
		log.Printf("порт открыт, жду хост")
		serveGuest(p)
		p.Close()
		log.Printf("порт закрыт")
		time.Sleep(time.Second)
	}
}

func serveGuest(port io.ReadWriteCloser) {
	lk := newLink(port)
	fr := newFrameReader(port)
	var s *session
	defer func() {
		if s != nil {
			s.kill()
		}
	}()
	var lastReq time.Time
	reqHello := func() {
		if time.Since(lastReq) > time.Second {
			lastReq = time.Now()
			if err := lk.ctl(0, tGuestHello); err != nil {
				vlog("запись в порт: %v", err)
			}
		}
	}
	reqHello()

	for {
		h, p, err := fr.next()
		if err != nil {
			vlog("чтение порта: %v", err)
			return
		}
		if len(p) < 5 {
			continue
		}
		typ, id, data := p[0], binary.BigEndian.Uint32(p[1:]), p[5:]

		if typ == tHello {
			if s == nil || s.isDead() || s.sid != h.sid {
				if s != nil {
					s.kill()
				}
				s = newSession(lk, h.sid, guestAccept)
				log.Printf("сессия %08x установлена", h.sid)
			}
			lk.ctl(h.sid, tAck)
			continue
		}
		if s != nil && s.isDead() {
			s = nil
		}
		if s == nil || h.sid != s.sid {
			reqHello()
			continue
		}
		if !isDataType(typ) {
			continue
		}
		if h.seq != s.seqIn+1 {
			log.Printf("рассинхронизация (seq %d, ждали %d) — запрашиваю новую сессию", h.seq, s.seqIn+1)
			s.kill()
			s = nil
			reqHello()
			continue
		}
		s.seqIn++
		s.lastRx.Store(time.Now().UnixNano())
		s.handle(typ, id, data)
	}
}

func guestAccept(st *stream, target string) {
	d := net.Dialer{Timeout: 15 * time.Second}
	c, err := d.Dial("tcp", target)
	if err != nil {
		vlog("dial %s: %v", target, err)
		st.s.send(tOpenRes, st.id, []byte{repFor(err)})
		st.s.drop(st.id)
		return
	}
	vlog("dial %s: ok", target)
	if err := st.s.send(tOpenRes, st.id, []byte{0}); err != nil {
		c.Close()
		return
	}
	relay(c, st)
}

// repFor переводит ошибку подключения в код SOCKS5 REP.
func repFor(err error) byte {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return 6
	}
	var de *net.DNSError
	if errors.As(err, &de) {
		return 4
	}
	if r := errnoRep(err); r != 0 {
		return r
	}
	return 1
}
