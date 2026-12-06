package link_test

import (
	"reflect"
	"testing"

	"github.com/MichaelKinsy/PiG/chord/next/link"
)

func TestFollowProtocolERNDL1242(t *testing.T) {
	codecs := []link.Codec{link.BinaryCodec, link.TextCodec}
	messages := []link.Message{
		&link.HoldMessage{
			Hold:        1,
			Type:        "app.board",
			Version:     1,
			Fingerprint: "0123456789abcdef",
			Params:      link.Text(`{}`),
			Address:     link.WireAddress{Kind: "server", Params: map[string]any{}},
			Follows:     &link.FollowSet{Members: []int{0, 2}, N: 3},
		},
		&link.FollowMessage{
			Origin:  link.Some(4),
			Hold:    2,
			Members: []int{1, 3},
			N:       5,
		},
		&link.FollowMessage{
			Hold:    2,
			Members: []int{},
			N:       6,
		},
		&link.BoundMessage{
			Holds: []link.BoundEntry{
				{
					Hold:    1,
					Granted: []int{0},
					Members: []link.BoundMember{{Member: 0, Value: link.Text(`"hi"`)}},
					Follows: link.Some(3),
				},
			},
		},
		&link.StateMessage{
			Holds: []link.StateEntry{
				{
					Hold:    1,
					Members: []link.StateMember{{Member: 1, Ops: link.Text(`[["r",1]]`)}},
					Retired: link.NoRetired,
					Fresh:   []link.FreshMember{{Member: 1, N: 3}},
				},
			},
		},
	}

	for _, codec := range codecs {
		t.Run(codec.Name(), func(t *testing.T) {
			for _, msg := range messages {
				raw, err := codec.Encode(msg)
				if err != nil {
					t.Fatalf("Encode(%T): %v", msg, err)
				}
				got, err := codec.Decode(raw)
				if err != nil {
					t.Fatalf("Decode(%T): %v", msg, err)
				}
				if _, err := link.CheckMessage(got, background); err != nil {
					t.Fatalf("CheckMessage(%T): %v", msg, err)
				}
				switch want := msg.(type) {
				case *link.FollowMessage:
					g, ok := got.(*link.FollowMessage)
					if !ok || g.Origin != want.Origin || g.Hold != want.Hold || g.N != want.N || !reflect.DeepEqual(g.Members, want.Members) {
						t.Fatalf("got %+v, want %+v", g, want)
					}
				case *link.HoldMessage:
					g, ok := got.(*link.HoldMessage)
					if !ok || g.Follows == nil || g.Follows.N != want.Follows.N || !reflect.DeepEqual(g.Follows.Members, want.Follows.Members) {
						t.Fatalf("got follows %+v, want %+v", g.Follows, want.Follows)
					}
				case *link.BoundMessage:
					g, ok := got.(*link.BoundMessage)
					if !ok || len(g.Holds) != 1 || g.Holds[0].Follows != want.Holds[0].Follows {
						t.Fatalf("got bound %+v, want %+v", g, want)
					}
				case *link.StateMessage:
					g, ok := got.(*link.StateMessage)
					if !ok || len(g.Holds) != 1 || !reflect.DeepEqual(g.Holds[0].Fresh, want.Holds[0].Fresh) {
						t.Fatalf("got state %+v, want %+v", g, want)
					}
				}
			}
		})
	}
}
