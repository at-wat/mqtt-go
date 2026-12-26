// Copyright 2019 The mqtt-go authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mqtt

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func TestReconnectClient_DefaultOptions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	keepAlive := 11

	cli, err := NewReconnectClient(
		&URLDialer{URL: "mqtt://localhost:1883"},
	)
	if err != nil {
		t.Fatalf("Unexpected error: '%v'", err)
	}
	cancel()
	if _, err = cli.Connect(ctx,
		"ReconnectClient",
		WithKeepAlive(uint16(keepAlive)),
	); !errors.Is(err, context.Canceled) {
		t.Fatalf("Expected error: '%v', got: '%v'", context.Canceled, err)
	}
	reconnCli := cli.(*reconnectClient)
	if int(reconnCli.options.Timeout/time.Second) != keepAlive {
		t.Errorf("Default Timeout should be same as KeepAlice, expected: %d, got %d",
			11, reconnCli.options.Timeout/time.Second,
		)
	}
	if int(reconnCli.options.PingInterval/time.Second) != keepAlive {
		t.Errorf("Default PingInterval should be same as KeepAlice, expected: %d, got %d",
			11, reconnCli.options.PingInterval/time.Second,
		)
	}
}

func TestReconnectClient_ResumeIncomingQoS2(t *testing.T) {
	t.Run("SessionPresent", func(t *testing.T) { testIncomingQoS2(t, true) })
	t.Run("NewSession", func(t *testing.T) { testIncomingQoS2(t, false) })
}

func testIncomingQoS2(t *testing.T, resume bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conns := make(chan net.Conn)
	cli, err := NewReconnectClient(DialerFunc(func(context.Context) (*BaseClient, error) {
		select {
		case conn := <-conns:
			return &BaseClient{Transport: conn}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}), WithReconnectWait(time.Millisecond, time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	received := make(chan *Message, 3)
	cli.Handle(HandlerFunc(func(msg *Message) { received <- msg }))

	connAck := func(resumed bool, code ConnectionReturnCode) net.Conn {
		t.Helper()
		client, broker := net.Pipe()
		t.Cleanup(func() { broker.Close() })
		deadline, _ := ctx.Deadline()
		if err := broker.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		select {
		case conns <- client:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if typ, _, _, err := readPacket(broker); err != nil || typ != packetConnect {
			t.Fatalf("Expected CONNECT, got %v, %v", typ, err)
		}
		var present byte
		if resumed {
			present = 1
		}
		if _, err := broker.Write([]byte{0x20, 2, present, byte(code)}); err != nil {
			t.Fatal(err)
		}
		return broker
	}
	connected := make(chan error, 1)
	go func() {
		_, err := cli.Connect(ctx, "cli", WithCleanSession(false))
		connected <- err
	}()
	first := connAck(false, ConnectionAccepted)
	if err := <-connected; err != nil {
		t.Fatal(err)
	}
	defer cli.Disconnect(ctx)

	// Drop the connection after PUBREC, before sending PUBREL.
	msg := &Message{Topic: "test", Payload: []byte("hello"), QoS: QoS2, ID: 42}
	if _, err := first.Write((&pktPublish{Message: msg}).Pack()); err != nil {
		t.Fatal(err)
	}
	if typ, _, id, err := readPacket(first); err != nil || typ != packetPubRec || !bytes.Equal(id, []byte{0, 42}) {
		t.Fatalf("Expected PUBREC for 42, got %v %x, %v", typ, id, err)
	}
	if len(received) != 0 {
		t.Fatal("Message delivered before PUBREL")
	}
	first.Close()

	// A refused connection has Session Present zero but does not start a new session.
	connAck(false, ServerUnavailable).Close()
	second := connAck(resume, ConnectionAccepted)
	if _, err := second.Write([]byte{0x62, 2, 0, 42}); err != nil {
		t.Fatal(err)
	}

	// Follow PUBREL with a marker to check delivery order without waiting for silence.
	reply := make(chan []byte, 1)
	go func() {
		buf := make([]byte, 4)
		n, _ := io.ReadFull(second, buf)
		reply <- buf[:n]
	}()
	marker := &Message{Topic: "end", QoS: QoS0}
	if _, err := second.Write((&pktPublish{Message: marker}).Pack()); err != nil {
		t.Fatal(err)
	}
	want := []*Message{marker}
	if resume {
		want = []*Message{msg, marker}
	}
	for _, expected := range want {
		select {
		case got := <-received:
			if got.ID != expected.ID || got.Topic != expected.Topic || !bytes.Equal(got.Payload, expected.Payload) {
				t.Fatalf("Expected %+v, got %+v", expected, got)
			}
		case <-ctx.Done():
			t.Fatalf("Missing message on %q after reconnect", expected.Topic)
		}
	}
	if resume {
		if got := <-reply; !bytes.Equal(got, []byte{0x70, 2, 0, 42}) {
			t.Fatalf("Expected PUBCOMP for 42, got %x", got)
		}
	}
}
