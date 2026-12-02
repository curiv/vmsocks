package main

import (
	"fmt"
	"log"
	"os"
	"runtime"
	"strings"
)

const usage = `vmsocks — SOCKS5 для хоста через Windows-VM по каналу QEMU (без сети)

  vmsocks guest [-port СПЕЦ] [-v]            агент в госте (Windows: режим по умолчанию)
  vmsocks host  [-link СПЕЦ] [-listen A:P] [-v]   SOCKS5-сервер на хосте

Канал (СПЕЦ):
  \\.\Global\org.vmsocks.0   virtio-serial порт (guest, Windows; нужен драйвер vioserial)
  COM1                       обычный последовательный порт (guest, Windows)
  unix:/tmp/vmsocks.sock     сокет chardev QEMU (host)
  unixl:/path / tcp:h:p      для отладки

QEMU:
  -chardev socket,id=vmsocks,path=/tmp/vmsocks.sock,server=on,wait=off
  -device virtio-serial-pci
  -device virtserialport,chardev=vmsocks,name=org.vmsocks.0
`

func main() {
	log.SetFlags(log.Ltime)
	args := os.Args[1:]
	mode := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		mode, args = args[0], args[1:]
	} else if runtime.GOOS == "windows" {
		mode = "guest"
	}
	// -v допускается в любом режиме
	for i, a := range args {
		if a == "-v" {
			verbose = true
			args = append(args[:i], args[i+1:]...)
			break
		}
	}
	switch mode {
	case "guest":
		guestMain(args)
	case "host":
		hostMain(args)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}
