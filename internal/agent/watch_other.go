//go:build !linux

package agent

import (
	"context"
	"errors"
	"net"
)

var errWatchLimit = errors.New("guest file watch descriptor limit reached")

func serveFileWatch(context.Context, net.Conn, *Decoder, *Encoder, Message) error {
	return errors.New("guest file watch requires Linux")
}
