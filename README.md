# vmsocks

**SOCKS5-прокси на хосте, трафик которого выходит через Windows-VM по каналу QEMU, без сети.**

*English: a SOCKS5 proxy on the host whose traffic leaves through a Windows QEMU guest, carried over a QEMU virtio-serial/COM channel instead of the network. Useful when a VPN client in the guest (e.g. Континент АП) cuts all guest networking, including the link to the host.*

```
приложение ─► SOCKS5 127.0.0.1:1080 ─► vmsocks host ═══ chardev QEMU ═══ vmsocks.exe ─► сеть Windows (через VPN)
                                         (Linux)        virtio-serial / COM            (в госте)
```

## Зачем

Некоторые VPN-клиенты (например, Континент АП) при запуске полностью отключают остальную сетевую часть Windows, и из VM пропадает связь с хостом. Канал QEMU (virtio-serial или COM-порт, проброшенный в unix-сокет) от сети не зависит, поэтому по нему можно продолжать пользоваться VPN гостя с хоста.

DNS-имена разрешаются в госте (то есть через VPN), поэтому используйте `socks5h://` / `--socks5-hostname`.

## Возможности

- Один бинарник без зависимостей (только стандартная библиотека Go), два режима: `host` и `guest`.
- Мультиплексирование нескольких соединений по одному каналу, с отдельным flow control на каждый поток.
- Кадры с CRC и номерами последовательности: мусор в канале пропускается, потеря данных обнаруживается.
- Любая сторона может перезапускаться в любой момент (в том числе `vmsocks.exe` в гостe при открытом канале), сессия восстанавливается сама.
- SOCKS5 CONNECT с адресами IPv4, IPv6 и доменными именами.

## Установка

Готовые бинарники нет смысла хранить в репозитории, соберите из исходников (нужен Go 1.21+):

```sh
# хост (Linux)
go build -ldflags "-s -w" -o vmsocks .

# гость (Windows 10+/Server 2016+)
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o vmsocks.exe .
```

## Настройка

### 1. QEMU

```
-chardev socket,id=vmsocks,path=/tmp/vmsocks.sock,server=on,wait=off
-device virtio-serial-pci
-device virtserialport,chardev=vmsocks,name=org.vmsocks.0
```

В Windows нужен драйвер **vioserial** из [virtio-win](https://github.com/virtio-win/virtio-win-pkg-scripts). В Диспетчере устройств в разделе «Системные устройства» должен быть «VirtIO Serial Driver». Если вместо него «PCI Simple Communications Controller» с жёлтым значком, драйвер не установлен.

Вариант без драйверов, медленнее (десятки-сотни КБ/с): обычный COM-порт.

```
-chardev socket,id=vmsocks,path=/tmp/vmsocks.sock,server=on,wait=off
-serial chardev:vmsocks
```

### 2. Хост

```sh
./vmsocks host                                   # SOCKS5 на 127.0.0.1:1080, канал unix:/tmp/vmsocks.sock
./vmsocks host -link unix:/tmp/vmsocks.sock -listen 127.0.0.1:1080 -v
```

### 3. Гость (Windows)

```
vmsocks.exe                      # virtio-порт \\.\Global\org.vmsocks.0
vmsocks.exe -port COM1 -v        # COM-порт, подробный лог
```

Для автозапуска используйте планировщик заданий (триггер «при входе в систему» или «при запуске»).

### 4. Проверка

```sh
curl --socks5-hostname 127.0.0.1:1080 https://example.com
```

> Если в окружении задан `NO_PROXY=localhost,127.0.0.1,…`, curl может обходить SOCKS-прокси для этих адресов. Для проверки на локальный сервис сбросьте переменную: `env -u NO_PROXY curl …`.

Порядок запуска не важен: обе стороны сами переподключаются. В логах при успехе видно «сессия … установлена» в госте и «гость подключён» на хосте.

## Параметры

| Режим | Флаг | По умолчанию | Описание |
|---|---|---|---|
| host | `-link` | `unix:/tmp/vmsocks.sock` | канал к гостю: `unix:/path`, `unixl:/path` (слушать), `tcp:h:p`, путь к char-устройству |
| host | `-listen` | `127.0.0.1:1080` | адрес SOCKS5-сервера |
| guest | `-port` | `\\.\Global\org.vmsocks.0` (Windows) | `\\.\Global\имя`, `COMn`, `unix:/path`, `tcp:h:p`, `/dev/virtio-ports/…` (Linux-гость) |
| оба | `-v` | выкл. | подробный лог |

## Устранение неполадок

**`Insufficient system resources exist to complete the requested service` при чтении порта.**
Драйвер vioserial отвечает ошибкой `ERROR_NO_SYSTEM_RESOURCES` (1450) на чтение. Агент читает порт небольшими порциями и при этой ошибке сам уменьшает размер буфера (в логе с `-v`). Если порт открывается и закрывается в цикле, сначала запустите хостовую часть: канал должен быть подключён на стороне хоста.

**Порт не открывается.** Проверьте драйвер vioserial и что в QEMU указано `name=org.vmsocks.0` (имя должно совпадать с `-port`).

**«гость недоступен» в логе хоста.** Агент в гостe не запущен или сессия ещё не установлена. Если гость молчит дольше 15 секунд, хост сбрасывает сессию и ждёт повторного подключения.

## Ограничения

- Только TCP (SOCKS5 CONNECT). UDP ASSOCIATE и BIND не поддерживаются.
- Аутентификации нет: не выставляйте `-listen` за пределы loopback.
- Бинарники Go 1.21+ работают на Windows 10 / Server 2016 и новее.
- Проверено: Linux-хост, Windows-гость с virtio-serial; логика протокола также прогонялась автотестами (параллельные загрузки, upload, рестарты сторон, обрывы посреди передачи) на unix-сокетах. COM-режим на реальной Windows не тестировался.

## Как устроено

Поверх канала идут кадры:

```
A5 5A | sid u32 | seq u32 | len u16 | hcrc u16 | payload[len] | crc32(payload)
payload: type u8 | stream u32 | data…
```

- `sid` идентифицирует сессию. Хост выбирает новый `sid` при каждом (пере)подключении и отправляет `HELLO`. Гость отвечает `ACK`; после рестарта гость сам просит новую сессию (`GUESTHELLO`).
- `seq` нумерует кадры данных. Пропуск номера означает потерю данных, и сессия пересоздаётся.
- Сообщения мультиплексора: `OPEN`, `OPEN_RES`, `DATA`, `FIN` (half-close), `RST`, `WINDOW` (кредиты, окно 256 КБ на поток), `PING`/`PONG`.
- Хост принимает SOCKS5, открывает поток с адресом назначения, гость делает `connect` и гонит данные в обе стороны.

Файлы: `frame.go` (кадры), `session.go` (сессия и потоки), `host.go` (SOCKS5 и хостовая сторона), `guest.go` (агент), `link.go` (способы открытия канала), `port_windows.go` (Windows overlapped I/O для virtio/COM), `port_other.go`.
