package main

import (
	"bufio"
	"encoding/binary"
	"hash/crc32"
	"io"
	"sync"
)

// Канальный уровень. Поверх «грязного» байтового потока (virtio-serial / COM /
// unix-сокет QEMU) кладём кадры с магией и CRC. Это даёт:
//   - ресинхронизацию после рестарта любой из сторон (мусор пропускается);
//   - обнаружение потери/порчи данных.
//
// Кадр: A5 5A | sid u32 | seq u32 | len u16 | hcrc u16 | payload[len] | crc32(payload)
// payload: type u8 | stream u32 | data...

const (
	hdrLen     = 14
	maxPayload = 4096
	maxData    = maxPayload - 5
)

func hcrc(b []byte) uint16 { return uint16(crc32.ChecksumIEEE(b)) }

type frameHdr struct{ sid, seq uint32 }

type frameReader struct{ br *bufio.Reader }

func newFrameReader(r io.Reader) *frameReader {
	return &frameReader{bufio.NewReaderSize(r, 1<<16)}
}

func (f *frameReader) next() (frameHdr, []byte, error) {
	for {
		hb, err := f.br.Peek(hdrLen)
		if err != nil {
			return frameHdr{}, nil, err
		}
		if hb[0] != 0xA5 || hb[1] != 0x5A || binary.BigEndian.Uint16(hb[12:]) != hcrc(hb[:12]) {
			f.br.Discard(1)
			continue
		}
		n := int(binary.BigEndian.Uint16(hb[10:]))
		if n > maxPayload {
			f.br.Discard(1)
			continue
		}
		// hb указывает в буфер bufio: второй Peek может сдвинуть его содержимое,
		// поэтому поля заголовка разбираем до него.
		h := frameHdr{binary.BigEndian.Uint32(hb[2:]), binary.BigEndian.Uint32(hb[6:])}
		full, err := f.br.Peek(hdrLen + n + 4)
		if err != nil {
			return frameHdr{}, nil, err
		}
		if crc32.ChecksumIEEE(full[hdrLen:hdrLen+n]) != binary.BigEndian.Uint32(full[hdrLen+n:]) {
			f.br.Discard(1)
			continue
		}
		p := make([]byte, n)
		copy(p, full[hdrLen:hdrLen+n])
		f.br.Discard(hdrLen + n + 4)
		return h, p, nil
	}
}

// link — потокобезопасная запись кадров в сырой канал.
type link struct {
	w   io.Writer
	wmu sync.Mutex
	buf []byte
}

func newLink(w io.Writer) *link {
	return &link{w: w, buf: make([]byte, hdrLen+maxPayload+4)}
}

// putLocked вызывать под l.wmu. Каждый кадр уходит одним Write.
func (l *link) putLocked(sid, seq uint32, typ byte, id uint32, data []byte) error {
	n := 5 + len(data)
	b := l.buf
	b[0], b[1] = 0xA5, 0x5A
	binary.BigEndian.PutUint32(b[2:], sid)
	binary.BigEndian.PutUint32(b[6:], seq)
	binary.BigEndian.PutUint16(b[10:], uint16(n))
	binary.BigEndian.PutUint16(b[12:], hcrc(b[:12]))
	p := b[hdrLen : hdrLen+n]
	p[0] = typ
	binary.BigEndian.PutUint32(p[1:], id)
	copy(p[5:], data)
	binary.BigEndian.PutUint32(b[hdrLen+n:], crc32.ChecksumIEEE(p))
	_, err := l.w.Write(b[:hdrLen+n+4])
	return err
}

// ctl — служебные кадры вне нумерации (HELLO/ACK/GUESTHELLO).
func (l *link) ctl(sid uint32, typ byte) error {
	l.wmu.Lock()
	defer l.wmu.Unlock()
	return l.putLocked(sid, 0, typ, 0, nil)
}
