//go:build windows

package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	k32                  = syscall.NewLazyDLL("kernel32.dll")
	pCreateEvent         = k32.NewProc("CreateEventW")
	pResetEvent          = k32.NewProc("ResetEvent")
	pGetOverlappedResult = k32.NewProc("GetOverlappedResult")
	pCancelIoEx          = k32.NewProc("CancelIoEx")
	pGetCommState        = k32.NewProc("GetCommState")
	pSetCommState        = k32.NewProc("SetCommState")
	pSetCommTimeouts     = k32.NewProc("SetCommTimeouts")
)

const (
	fileFlagOverlapped  = 0x40000000
	errOperationAborted = syscall.Errno(995)
	writeTimeoutMs      = 10000
	ioChunk             = 4096
)

type dcb struct {
	DCBlength  uint32
	BaudRate   uint32
	Flags      uint32
	wReserved  uint16
	XonLim     uint16
	XoffLim    uint16
	ByteSize   byte
	Parity     byte
	StopBits   byte
	XonChar    byte
	XoffChar   byte
	ErrorChar  byte
	EofChar    byte
	EvtChar    byte
	wReserved1 uint16
}

type commTimeouts struct {
	ReadIntervalTimeout         uint32
	ReadTotalTimeoutMultiplier  uint32
	ReadTotalTimeoutConstant    uint32
	WriteTotalTimeoutMultiplier uint32
	WriteTotalTimeoutConstant   uint32
}

// winPort — порт с overlapped I/O. Синхронные хэндлы в Windows сериализуют
// чтение и запись, поэтому ReadFile и WriteFile параллельно возможны только так.
type winPort struct {
	h        syscall.Handle
	rev, wev syscall.Handle
	rov, wov *syscall.Overlapped

	mu       sync.RWMutex // RLock на время операции, Lock — при закрытии
	closed   bool
	closing  bool
	rmu, wmu sync.Mutex
	rsize    int // текущий размер чтения; уменьшается при ERROR_NO_SYSTEM_RESOURCES
}

func normPortName(spec string) string {
	if strings.HasPrefix(spec, `\\`) {
		return spec
	}
	if isCom(spec) {
		return `\\.\` + spec
	}
	return `\\.\Global\` + spec
}

func isCom(spec string) bool {
	s := strings.ToUpper(spec)
	s = strings.TrimPrefix(s, `\\.\`)
	return strings.HasPrefix(s, "COM")
}

func newEvent() (syscall.Handle, error) {
	r, _, e := pCreateEvent.Call(0, 1, 0, 0)
	if r == 0 {
		return 0, e
	}
	return syscall.Handle(r), nil
}

func openSerial(spec string) (io.ReadWriteCloser, error) {
	name, err := syscall.UTF16PtrFromString(normPortName(spec))
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(name, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil,
		syscall.OPEN_EXISTING, fileFlagOverlapped, 0)
	if err != nil {
		return nil, err
	}
	p := &winPort{h: h, rov: new(syscall.Overlapped), wov: new(syscall.Overlapped), rsize: ioChunk}
	if p.rev, err = newEvent(); err != nil {
		syscall.CloseHandle(h)
		return nil, err
	}
	if p.wev, err = newEvent(); err != nil {
		syscall.CloseHandle(p.rev)
		syscall.CloseHandle(h)
		return nil, err
	}
	if isCom(spec) {
		d := &dcb{DCBlength: uint32(unsafe.Sizeof(dcb{}))}
		if r, _, e := pGetCommState.Call(uintptr(h), uintptr(unsafe.Pointer(d))); r == 0 {
			p.Close()
			return nil, e
		}
		d.BaudRate = 115200
		d.ByteSize = 8
		d.Parity = 0
		d.StopBits = 0
		d.Flags = 1 | 1<<4 | 1<<12 // fBinary | DTR_CONTROL_ENABLE | RTS_CONTROL_ENABLE, без flow control
		if r, _, e := pSetCommState.Call(uintptr(h), uintptr(unsafe.Pointer(d))); r == 0 {
			p.Close()
			return nil, e
		}
		// чтение возвращается, как только есть хоть байт, иначе ждёт до 200 мс
		t := &commTimeouts{ReadIntervalTimeout: 0xFFFFFFFF, ReadTotalTimeoutMultiplier: 0xFFFFFFFF, ReadTotalTimeoutConstant: 200}
		pSetCommTimeouts.Call(uintptr(h), uintptr(unsafe.Pointer(t)))
	}
	return p, nil
}

// op выполняет одну overlapped-операцию. timeoutMs=0xFFFFFFFF — ждать бесконечно.
func (p *winPort) op(write bool, b []byte, ov *syscall.Overlapped, ev syscall.Handle, timeoutMs uint32) (int, error) {
	*ov = syscall.Overlapped{HEvent: ev}
	pResetEvent.Call(uintptr(ev))
	var n uint32
	var err error
	if write {
		err = syscall.WriteFile(p.h, b, &n, ov)
	} else {
		err = syscall.ReadFile(p.h, b, &n, ov)
	}
	if err == nil {
		return int(n), nil
	}
	if err != syscall.ERROR_IO_PENDING {
		return 0, fmt.Errorf("ReadFile/WriteFile: %w", err)
	}
	timedOut := false
	if r, _ := syscall.WaitForSingleObject(ev, timeoutMs); r == syscall.WAIT_TIMEOUT {
		timedOut = true
		pCancelIoEx.Call(uintptr(p.h), uintptr(unsafe.Pointer(ov)))
	}
	r1, _, e1 := pGetOverlappedResult.Call(uintptr(p.h), uintptr(unsafe.Pointer(ov)), uintptr(unsafe.Pointer(&n)), 1)
	if r1 == 0 {
		if timedOut && e1 == errOperationAborted {
			return int(n), errors.New("vmsocks: тайм-аут записи в порт (хост не подключён?)")
		}
		return int(n), fmt.Errorf("GetOverlappedResult: %w", e1)
	}
	return int(n), nil
}

func (p *winPort) Read(b []byte) (int, error) {
	p.rmu.Lock()
	defer p.rmu.Unlock()
	for {
		if len(b) > p.rsize {
			b = b[:p.rsize]
		}
		p.mu.RLock()
		if p.closing || p.closed {
			p.mu.RUnlock()
			return 0, io.ErrClosedPipe
		}
		n, err := p.op(false, b, p.rov, p.rev, 0xFFFFFFFF)
		p.mu.RUnlock()
		if err != nil {
			var en syscall.Errno
			if errors.As(err, &en) && en == 1450 && p.rsize > 1 {
				p.rsize = max(1, p.rsize/4)
				vlog("ERROR_NO_SYSTEM_RESOURCES при чтении, уменьшаю буфер до %d", p.rsize)
				continue
			}
			return 0, fmt.Errorf("чтение (буфер %d): %w", len(b), err)
		}
		if n > 0 {
			return n, nil
		}
		// n == 0: тайм-аут COM-порта, читаем снова
	}
}

func (p *winPort) Write(b []byte) (int, error) {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closing || p.closed {
		return 0, io.ErrClosedPipe
	}
	total := 0
	for total < len(b) {
		chunk := b[total:]
		if len(chunk) > ioChunk {
			chunk = chunk[:ioChunk]
		}
		n, err := p.op(true, chunk, p.wov, p.wev, writeTimeoutMs)
		total += n
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}

func (p *winPort) Close() error {
	p.mu.RLock()
	p.closing = true // гонка безобидна: флаг только ускоряет выход
	p.mu.RUnlock()
	for !p.mu.TryLock() {
		pCancelIoEx.Call(uintptr(p.h), 0)
		time.Sleep(10 * time.Millisecond)
	}
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	syscall.CloseHandle(p.h)
	syscall.CloseHandle(p.rev)
	syscall.CloseHandle(p.wev)
	return nil
}

// errnoRep: коды Winsock → SOCKS5 REP.
func errnoRep(err error) byte {
	var en syscall.Errno
	if errors.As(err, &en) {
		switch en {
		case 10061: // WSAECONNREFUSED
			return 5
		case 10051: // WSAENETUNREACH
			return 3
		case 10065, 10064: // WSAEHOSTUNREACH, WSAEHOSTDOWN
			return 4
		case 10060: // WSAETIMEDOUT
			return 6
		}
	}
	return 0
}
