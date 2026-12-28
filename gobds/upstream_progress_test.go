package gobds

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"github.com/smell-of-curry/gobds/gobds/session"
)

func TestPrivateDialBoundedReason(t *testing.T) {
	if packet.DisconnectReasonBrokenData != 159 {
		t.Fatal("review reason holes on pin update")
	}
	known := 0
	for i := int32(-1000); i <= 1000; i++ {
		want := int32(-1)
		if i >= 0 && i <= 159 {
			want = i
		}
		switch i {
		case 24, 36, 39, 62, 66, 67, 69, 89, 109:
			want = -1
		}
		if boundedReason(i) != want {
			t.Fatal("wrong enum normalization")
		}
		if want >= 0 {
			known++
		}
	}
	if known != 151 {
		t.Fatal("wrong enum coverage")
	}
}
func TestPrivateDialSnapshot(t *testing.T) {
	p := &privateDialProtocol{Protocol: minecraft.DefaultProtocol}
	other := &privateDialProtocol{Protocol: minecraft.DefaultProtocol}
	for _, pk := range []packet.Packet{
		&packet.LevelChunk{RawPayload: make([]byte, 1<<20)}, &packet.StartGame{WorldName: "sensitive"}, &packet.Disconnect{Reason: packet.DisconnectReasonAsyncJoinTaskDenied, HideDisconnectionScreen: true, Message: "sensitive"}, &packet.Disconnect{Reason: packet.DisconnectReasonNoReason}, &packet.ItemRegistry{},
	} {
		out := p.ConvertToLatest(pk, nil)
		if len(out) != 1 || out[0] != pk {
			t.Fatal("packet changed")
		}
	}
	s := p.finish()
	if s.stages() != "game" || uint32(s)&hiddenScreen == 0 || uint32(s)>>reasonShift != 119 || other.finish() != 0 {
		t.Fatal("contaminated or mixed snapshot")
	}
	p.ConvertToLatest(&packet.Disconnect{Reason: packet.DisconnectReasonServerFull}, nil)
	if p.seen.Load() != dialEnded {
		t.Fatal("observed a post-dial packet")
	}
}
func TestPrivateDialRace(t *testing.T) {
	for range 1000 {
		p := &privateDialProtocol{Protocol: minecraft.DefaultProtocol}
		var group sync.WaitGroup
		group.Go(func() { p.ConvertToLatest(&packet.Disconnect{Reason: packet.DisconnectReasonServerFull}, nil) })
		group.Go(func() {
			p.ConvertToLatest(&packet.Disconnect{Reason: packet.DisconnectReasonNoReason, HideDisconnectionScreen: true}, nil)
		})
		x := uint32(p.finish())
		group.Wait()
		if x != 0 && x != sawDisconnect|(26<<reasonShift) && x != sawDisconnect|hiddenScreen|(41<<reasonShift) {
			t.Fatal("torn snapshot")
		}
		if p.seen.Load() != dialEnded {
			t.Fatal("reopened snapshot")
		}
	}
}
func TestPrivateDialOtherFailure(t *testing.T) {
	for _, cause := range []error{errors.New("synthetic-private-transport"), context.Canceled, context.DeadlineExceeded} {
		var out bytes.Buffer
		l := slog.New(slog.NewTextHandler(&out, nil))
		srv := &Server{Log: l, DialerFunc: func(login.IdentityData, login.ClientData, context.Context) (session.Conn, error) { return nil, cause }}
		gb := &GoBDS{conf: &Config{Log: l}}
		_, o, e := gb.accept(privateDialClient{&admissionConn{ctx: t.Context()}}, srv, t.Context(), &joinTimings{})
		timeout := errors.Is(cause, context.DeadlineExceeded)
		if e == nil || e.Error() != "error dialing connection" || timeout != (o == joinBackendDialTimeout) || !bytes.Contains(out.Bytes(), []byte("dial_decoded=none")) || bytes.Contains(out.Bytes(), []byte("synthetic-private")) || bytes.Contains(out.Bytes(), []byte("disconnect_")) {
			t.Fatal("bad failure diagnostic")
		}
	}
}

var dialOutput []packet.Packet

func BenchmarkPrivateDial(b *testing.B) {
	p := &privateDialProtocol{Protocol: minecraft.DefaultProtocol}
	p.finish()
	for _, item := range []struct {
		name string
		p    minecraft.Protocol
	}{{"default", minecraft.DefaultProtocol}, {"observer", p}} {
		pk := &packet.LevelChunk{RawPayload: make([]byte, 1<<20)}
		b.Run(item.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				dialOutput = item.p.ConvertToLatest(pk, nil)
			}
		})
	}
}
