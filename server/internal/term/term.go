// Package term bridges a websocket to `tmux attach` running in a pty.
//
// Client → server: text frames with JSON {"t":"i","d":"<input>"},
// {"t":"r","c":cols,"r":rows} or {"t":"p"} (ping). Server → client: binary
// frames of raw output; text frames {"t":"pong"} and {"t":"exit"}.
package term

import (
	"encoding/json"
	"errors"
	"log"
	"sync"
	"time"

	"claudehub/internal/tmux"

	"github.com/creack/pty"
	"github.com/gorilla/websocket"
)

type msg struct {
	T string `json:"t"`
	D string `json:"d"`
	C int    `json:"c"`
	R int    `json:"r"`
}

// MaxConns caps concurrent terminals (each is a `tmux attach` process).
const MaxConns = 24

// writeWait bounds each write to the client; a stalled one is dropped.
const writeWait = 10 * time.Second

// pingEvery/pongWait detect a peer that vanished without closing (a laptop
// that went to sleep): an idle terminal writes nothing, so without pings its
// `tmux attach` and its slot would stay pinned until TCP gives up.
const (
	pingEvery = 25 * time.Second
	pongWait  = 60 * time.Second
)

// Size bounds a client-reported terminal size: tmux resizes the shared window
// to the latest client, so a bogus size must not reach it.
func Size(cols, rows int) (uint16, uint16) {
	if cols <= 0 || rows <= 0 {
		return 120, 40
	}
	return uint16(min(max(cols, 10), 1000)), uint16(min(max(rows, 4), 500))
}

// ErrTooMany is returned by Acquire when MaxConns terminals are open.
var ErrTooMany = errors.New("打开的终端太多了，先关掉几个标签页")

var (
	liveMu sync.Mutex
	open   int
)

// Acquire reserves a terminal slot; call release exactly once when done.
func Acquire() (release func(), err error) {
	liveMu.Lock()
	defer liveMu.Unlock()
	if open >= MaxConns {
		return nil, ErrTooMany
	}
	open++
	var once sync.Once
	return func() {
		once.Do(func() {
			liveMu.Lock()
			open--
			liveMu.Unlock()
		})
	}, nil
}

// Open is the number of reserved terminal slots.
func Open() int {
	liveMu.Lock()
	defer liveMu.Unlock()
	return open
}

var stops = struct {
	sync.Mutex
	m map[int]func()
	n int
}{m: map[int]func(){}}

// CloseAll stops every `tmux attach` this process started (on shutdown, so
// no orphaned clients stay behind after a restart).
func CloseAll() {
	stops.Lock()
	fns := make([]func(), 0, len(stops.m))
	for _, f := range stops.m {
		fns = append(fns, f)
	}
	stops.Unlock()
	for _, f := range fns {
		f()
	}
}

// Serve attaches to session over ws until either side closes.
func Serve(ws *websocket.Conn, session string, c, r int) {
	defer ws.Close()
	cols, rows := Size(c, r)
	ws.SetReadLimit(1 << 20) // input and resize messages are tiny
	cmd := tmux.Command("attach-session", "-t", "="+session)
	cmd.Env = append(cmd.Env, "TERM=xterm-256color", "COLORTERM=truecolor", "LANG=C.UTF-8")
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
	if err != nil {
		ws.WriteMessage(websocket.TextMessage, []byte("\r\n[无法连接会话: "+err.Error()+"]\r\n"))
		return
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			f.Close()
			if cmd.Process != nil {
				cmd.Process.Kill() // only detaches this client; the session lives on
			}
		})
	}
	stops.Lock()
	stops.n++
	id := stops.n
	stops.m[id] = stop
	stops.Unlock()
	defer func() {
		stop()
		cmd.Wait()
		stops.Lock()
		delete(stops.m, id)
		stops.Unlock()
	}()

	var wmu sync.Mutex // the pinger and the output pump both write
	ws.SetReadDeadline(time.Now().Add(pongWait))
	ws.SetPongHandler(func(string) error { return ws.SetReadDeadline(time.Now().Add(pongWait)) })
	pingDone := make(chan struct{})
	defer close(pingDone)
	go func() {
		t := time.NewTicker(pingEvery)
		defer t.Stop()
		for {
			select {
			case <-pingDone:
				return
			case <-t.C:
				wmu.Lock()
				err := ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait))
				wmu.Unlock()
				if err != nil {
					stop()
					ws.Close()
					return
				}
			}
		}
	}()
	go func() {
		defer stop()
		buf := make([]byte, 32*1024)
		for {
			n, err := f.Read(buf)
			if n > 0 {
				wmu.Lock()
				ws.SetWriteDeadline(time.Now().Add(writeWait)) // a dead client must not pin the pty
				werr := ws.WriteMessage(websocket.BinaryMessage, buf[:n])
				wmu.Unlock()
				if werr != nil {
					return
				}
			}
			if err != nil {
				wmu.Lock()
				ws.SetWriteDeadline(time.Now().Add(writeWait))
				ws.WriteMessage(websocket.TextMessage, []byte(`{"t":"exit"}`))
				wmu.Unlock()
				ws.Close()
				return
			}
		}
	}()

	for {
		_, data, err := ws.ReadMessage()
		if err != nil {
			return
		}
		ws.SetReadDeadline(time.Now().Add(pongWait))
		var m msg
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.T {
		case "i":
			if _, err := f.Write([]byte(m.D)); err != nil {
				return
			}
		case "p": // liveness check from the page: answer at once
			wmu.Lock()
			ws.SetWriteDeadline(time.Now().Add(writeWait))
			werr := ws.WriteMessage(websocket.TextMessage, []byte(`{"t":"pong"}`))
			wmu.Unlock()
			if werr != nil {
				return
			}
		case "r":
			if m.C > 0 && m.R > 0 {
				c, r := Size(m.C, m.R)
				if err := pty.Setsize(f, &pty.Winsize{Cols: c, Rows: r}); err != nil {
					log.Printf("resize: %v", err)
				}
			}
		}
	}
}
