package v2

import (
	"bufio"
	"io"
	"log"
	"time"

	"github.com/valyala/fasthttp/fasthttputil"
)

// sseStream connects fasthttp's response lifecycle to client cleanup. A network
// write failure closes this reader, releasing the quota and stopping the writer
// without waiting for another keepalive tick.
type sseStream struct {
	io.ReadCloser
	onClose func()
}

func (s *sseStream) Close() error {
	// Unblock a writer in Flush before cleanup, which can wait for the manager.
	err := s.ReadCloser.Close()
	s.onClose()
	return err
}

func newSSEStream(manager *ClientManager, client *Client, write func(*bufio.Writer)) *sseStream {
	// Preserve the buffered pipe used by fasthttp.NewStreamReader, while
	// initializing the transport closer before starting the writer goroutine.
	pipe := fasthttputil.NewPipeConns()
	reader, writer := pipe.Conn2(), pipe.Conn1()
	client.closeTransport = func(_ error) error { return reader.Close() }
	stream := &sseStream{
		ReadCloser: reader,
		onClose:    func() { disconnectClient(manager, client, nil) },
	}
	go func() {
		defer writer.Close()
		defer stream.onClose()
		buffer := bufio.NewWriter(writer)
		write(buffer)
		_ = buffer.Flush()
	}()
	return stream
}

func writeSSEStream(w *bufio.Writer, client *Client, id *string, registered <-chan struct{}) {
	// Acknowledge only after the manager has installed the subscription indexes.
	select {
	case <-registered:
	case <-client.done:
		return
	}
	if err := writeSSE(w, "connected", StatusResponse{Id: id, Status: "subscribed"}); err != nil {
		log.Printf("[v2] write connected frame: %v", err)
		return
	}
	log.Printf("[v2] Client %s connected via SSE", client.ID)

	keepAlive := time.NewTicker(15 * time.Second)
	defer keepAlive.Stop()
	for {
		select {
		case <-client.done:
			return
		case msg := <-client.sendChan:
			if msg.flushed != nil {
				// Each preceding writeSSEBytes call has already flushed.
				close(msg.flushed)
				continue
			}
			if err := writeSSEBytes(w, "event", msg.data); err != nil {
				log.Printf("[v2] SSE event write failed for client %s: %v", client.ID, err)
				return
			}
		case <-keepAlive.C:
			if err := writeSSEComment(w, "keepalive"); err != nil {
				log.Printf("[v2] SSE keepalive write failed for client %s: %v", client.ID, err)
				return
			}
		}
	}
}
