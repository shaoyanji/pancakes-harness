package model

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"time"

	"pancakes-harness/internal/assembler"
)

const DefaultRPCPacketBytes = 64 << 10

// RPCAdapter makes one JSON-RPC 2.0 call per local Unix socket connection.
type RPCAdapter struct {
	socket      string
	packetBytes int
	timeout     time.Duration
}

func NewRPCAdapter(socket string, packetBytes int, timeout time.Duration) (*RPCAdapter, error) {
	if !filepath.IsAbs(socket) {
		return nil, fmt.Errorf("rpc model endpoint must be an absolute Unix socket path")
	}
	if packetBytes <= 0 {
		return nil, fmt.Errorf("rpc packet limit must be positive")
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &RPCAdapter{socket: socket, packetBytes: packetBytes, timeout: timeout}, nil
}

func (a *RPCAdapter) Name() string { return "rpc" }

func (a *RPCAdapter) PacketBudget() assembler.Budget {
	return assembler.Budget{RPCPacketBytes: a.packetBytes}
}

func (a *RPCAdapter) StatelessCall(ctx context.Context, req Request) ([]byte, error) {
	if len(req.Packet) > a.packetBytes {
		return nil, assembler.ErrPacketRejectedBudget
	}
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	result, err := a.exchange(ctx, req.Packet)
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("%w: rpc: %w", ErrAdapterCallFailed, err)
	}
	return result, nil
}

func (a *RPCAdapter) exchange(ctx context.Context, packet []byte) ([]byte, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", a.socket)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	// The packet is already encoded. Keep it as named parameters so it
	// isn't quoted a second time. Each connection has exactly one caller.
	request := struct {
		Version string          `json:"jsonrpc"`
		ID      int             `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}{"2.0", 1, "model.statelessCall", packet}
	if err := json.NewEncoder(conn).Encode(request); err != nil {
		return nil, err
	}

	const maxResponseBytes = 1 << 20
	frame, err := bufio.NewReader(io.LimitReader(conn, maxResponseBytes)).ReadBytes('\n')
	if err != nil {
		return nil, fmt.Errorf("incomplete or oversized response: %w", err)
	}
	var reply struct {
		Version string          `json:"jsonrpc"`
		ID      int             `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(frame, &reply); err != nil || reply.Version != "2.0" || reply.ID != 1 {
		return nil, fmt.Errorf("invalid response envelope")
	}
	if reply.Error != nil || len(reply.Result) == 0 || reply.Result[0] != '{' {
		return nil, fmt.Errorf("missing result or remote error")
	}
	return reply.Result, nil
}
