package llm

import (
	"net"

	"github.com/gorilla/websocket"
)

// codexWSConnection has one reader even between requests, so Gorilla can
// handle control frames and observe peer shutdown before the next write.
type codexWSConnection struct {
	conn            *websocket.Conn
	maxMessageBytes int
	frames          chan []byte
	stop            chan struct{}
	done            chan struct{}
	readErr         error // read only after frames has been closed
}

func newCodexWSConnection(conn *websocket.Conn, maxMessageBytes int) *codexWSConnection {
	c := &codexWSConnection{
		conn:            conn,
		maxMessageBytes: maxMessageBytes,
		frames:          make(chan []byte, 1),
		stop:            make(chan struct{}),
		done:            make(chan struct{}),
	}
	go c.read()
	return c
}

func (c *codexWSConnection) read() {
	defer close(c.done)
	defer close(c.frames)
	defer c.conn.Close()

	for {
		_, frame, err := c.conn.ReadMessage()
		if err != nil {
			c.readErr = err
			return
		}
		select {
		case c.frames <- frame:
		case <-c.stop:
			c.readErr = net.ErrClosed
			return
		}
	}
}

func (c *codexWSConnection) closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func (c *codexWSConnection) close() {
	close(c.stop)
	_ = c.conn.Close()
}
