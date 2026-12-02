package main

import (
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	lisMu sync.Mutex
	lis   = map[string]net.Listener{}
)

// openLink открывает канал по спецификации:
//
//	unix:/path    — подключиться к unix-сокету (chardev QEMU с server=on)
//	unixl:/path   — слушать unix-сокет и ждать подключения (chardev QEMU без server)
//	tcp:host:port — TCP (для отладки)
//	иначе         — последовательный порт/char-устройство (COMx, \\.\Global\имя, /dev/...)
func openLink(spec string) (io.ReadWriteCloser, error) {
	switch {
	case strings.HasPrefix(spec, "unix:"):
		return net.DialTimeout("unix", spec[5:], 3*time.Second)
	case strings.HasPrefix(spec, "tcp:"):
		return net.DialTimeout("tcp", spec[4:], 3*time.Second)
	case strings.HasPrefix(spec, "unixl:"):
		path := spec[6:]
		lisMu.Lock()
		l, ok := lis[path]
		if !ok {
			os.Remove(path)
			var err error
			l, err = net.Listen("unix", path)
			if err != nil {
				lisMu.Unlock()
				return nil, err
			}
			lis[path] = l
		}
		lisMu.Unlock()
		return l.Accept()
	}
	return openSerial(spec)
}
