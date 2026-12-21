package jsonrpc2

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"time"
)

// DefaultPacketBufferSize is the default datagram size limit in bytes.
// It fits the largest IPv4 UDP payload. IPv6 UDP payloads can reach 65527
// bytes and Unix datagrams can be larger. A datagram over the configured
// limit is discarded, with a best-effort Message too large reply when the
// sender address is known.
const DefaultPacketBufferSize = 65507

type streamReadFunc func([]byte) (int, error)

func (read streamReadFunc) Read(buf []byte) (int, error) {
	return read(buf)
}

func (rp *RPCServer) streamNext(ctx context.Context) func() (message, error) {
	if rp.IdleTimeout <= 0 {
		return newStreamScanner(rp.stream, rp.MaxMessageSize, rp.MaxBatch).next
	}

	conn, hasDeadline := rp.stream.(interface{ SetReadDeadline(time.Time) error })

	var (
		pendingDeadline time.Time
		timer           *time.Timer
	)

	reader := streamReadFunc(func(buf []byte) (int, error) {
		if !pendingDeadline.IsZero() {
			deadline := pendingDeadline
			pendingDeadline = time.Time{}

			if hasDeadline {
				if err := conn.SetReadDeadline(deadline); err != nil {
					return 0, err
				}

				rp.readDeadlineSet = true

				if err := ctx.Err(); err != nil {
					return 0, err
				}
			} else if rp.closeStream != nil {
				timer = time.AfterFunc(time.Until(deadline), func() { _ = rp.Close() })
			}
		}

		return rp.stream.Read(buf)
	})
	scanner := newStreamScanner(reader, rp.MaxMessageSize, rp.MaxBatch)

	return func() (message, error) {
		// Start the budget now, but arm it only if the frame needs more bytes.
		pendingDeadline = time.Now().Add(rp.IdleTimeout)

		msg, err := scanner.next()

		if timer != nil {
			expired := !timer.Stop()
			timer = nil

			if expired && err != nil {
				return msg, errors.Join(err, os.ErrDeadlineExceeded)
			}
		}

		return msg, err
	}
}

// Reads and writes check the transport context after setting an idle deadline.
// If an idle deadline overwrites the immediate deadline set here, that check
// sees the cancellation and skips the I/O.
func (rp *RPCServer) interrupt(ctx context.Context) (readSet, writeSet bool) {
	if rp.stream != nil && rp.closeStream == nil && ctx.Err() == nil {
		// Run has finished reading. Only a write already in progress needs an interrupt.
		if rp.writeMu.TryLock() {
			rp.writeMu.Unlock()
			return false, false
		}

		writer, ok := rp.stream.(interface{ SetWriteDeadline(time.Time) error })

		return false, ok && writer.SetWriteDeadline(time.Now()) == nil
	}

	return setTransportDeadline(rp.transport(), time.Now(), rp.closeStream)
}

func (rp *RPCServer) clearStreamDeadlines(interruptedRead, interruptedWrite bool) {
	if reader, ok := rp.stream.(interface{ SetReadDeadline(time.Time) error }); ok && (rp.readDeadlineSet || interruptedRead) {
		_ = reader.SetReadDeadline(time.Time{})
	}

	if writer, ok := rp.stream.(interface{ SetWriteDeadline(time.Time) error }); ok && (rp.writeDeadlineSet || interruptedWrite) {
		_ = writer.SetWriteDeadline(time.Time{})
	}

	rp.readDeadlineSet, rp.writeDeadlineSet = false, false
}

// transport is nil for the one-shot server behind an HTTPHandler.
func (rp *RPCServer) transport() any {
	if rp.packet != nil {
		return rp.packet
	}

	return rp.stream
}

func setTransportDeadline(conn any, deadline time.Time, fallback func() error) (readSet, writeSet bool) {
	read, readDeadline := conn.(interface{ SetReadDeadline(time.Time) error })
	write, writeDeadline := conn.(interface{ SetWriteDeadline(time.Time) error })

	if (!readDeadline || !writeDeadline) && fallback != nil {
		_ = fallback()

		return false, false
	}

	if readDeadline {
		readSet = read.SetReadDeadline(deadline) == nil
	}

	if writeDeadline {
		writeSet = write.SetWriteDeadline(deadline) == nil
	}

	return readSet, writeSet
}

func (rp *RPCServer) readPacket(ctx context.Context, buffer []byte) (message, error) {
	if rp.IdleTimeout > 0 {
		if err := rp.packet.SetReadDeadline(time.Now().Add(rp.IdleTimeout)); err != nil {
			return message{}, err
		}
	}

	if err := ctx.Err(); err != nil {
		return message{}, err
	}

	n, from, err := rp.packet.ReadFrom(buffer)
	if n == len(buffer) || isMsgSizeError(err) {
		return message{from: from}, ErrJSONTooLarge
	}

	if err != nil {
		return message{from: from}, err
	}

	return scan(bytes.Clone(buffer[:n]), from, rp.MaxBatch)
}

func (rp *RPCServer) writeResponse(ctx context.Context, value any, from net.Addr) error {
	rp.writeMu.Lock()
	defer rp.writeMu.Unlock()

	if rp.stream != nil && rp.closeStream == nil && !rp.WaitOnClose && ctx.Err() != nil {
		// Shutdown interrupts writes already holding writeMu. New writes must stop here.
		if _, ok := rp.stream.(interface{ SetWriteDeadline(time.Time) error }); ok {
			return ctx.Err()
		}
	}

	raw, err := appendResponse(rp.responseBuf[:0], value)
	if err != nil {
		return err
	}

	if rp.stream != nil {
		raw = append(raw, '\n')
	}

	rp.responseBuf = raw

	transport := rp.transport()
	if transport == nil {
		return nil
	}

	var timer *time.Timer

	if rp.IdleTimeout > 0 {
		switch conn := transport.(type) {
		case interface{ SetWriteDeadline(time.Time) error }:
			if deadlineErr := conn.SetWriteDeadline(time.Now().Add(rp.IdleTimeout)); deadlineErr != nil {
				return deadlineErr
			}

			rp.writeDeadlineSet = true

			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
		case io.Closer:
			timer = time.AfterFunc(rp.IdleTimeout, func() { _ = rp.Close() })
		}
	}

	if rp.packet != nil {
		_, err = rp.packet.WriteTo(raw, from)
	} else {
		_, err = rp.stream.Write(raw)
	}

	if timer != nil && !timer.Stop() && err != nil {
		err = errors.Join(err, os.ErrDeadlineExceeded)
	}

	if err != nil {
		return errors.Join(err, ctx.Err())
	}

	return nil
}
