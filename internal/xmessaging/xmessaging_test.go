package xmessaging

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openpak/x360-common/wire"
)

const (
	alice = 0x0009000000000001
	bob   = 0x0009000000000002
	hdrZ  = "0000000000000000000000000000000000000000000000000000000000000000"
)

type ids struct{}

func (ids) Identity(_ context.Context, a string) (uint64, string, error) {
	if a == "acct-bob" {
		return bob, "Bob", nil
	}
	return alice, "Friend", nil
}
func (ids) AccountByXUID(_ context.Context, x uint64) (string, bool, error) {
	switch x {
	case alice:
		return "acct-alice", true, nil
	case bob:
		return "acct-bob", true, nil
	default:
		return "", false, nil
	}
}

type fakeSocial struct {
	blocks [][2]string
	err    error
}

func (f *fakeSocial) Block(_ context.Context, blocker, blocked string) error {
	if f.err != nil {
		return f.err
	}
	f.blocks = append(f.blocks, [2]string{blocker, blocked})
	return nil
}

func newH(t *testing.T) *Handler {
	st := NewMemoryStore()
	// 2026-11-02 00:00 UTC = 752198400 s after 2003-01-01.
	return &Handler{Store: st, IDs: ids{}, Now: func() time.Time { return time.Unix(752198400+epoch2003, 0) }}
}

func req(typ uint32, f []byte) []byte {
	b := make([]byte, hdrLen, hdrLen+len(f))
	binary.LittleEndian.PutUint32(b, typ)
	binary.LittleEndian.PutUint32(b[4:], uint32(len(f)))
	return append(b, f...)
}

func u(vals ...uint64) []byte { // xuid then u32s
	b := binary.LittleEndian.AppendUint64(nil, vals[0])
	for _, v := range vals[1:] {
		b = binary.LittleEndian.AppendUint32(b, uint32(v))
	}
	return b
}

func call(t *testing.T, h *Handler, who uint64, body []byte) []byte {
	t.Helper()
	r := httptest.NewRequest("POST", Path, bytes.NewReader(body))
	r.Header.Set(wire.UsersHeader, hex16(who)+":acct")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	return w.Body.Bytes()
}

func mustHex(s string) []byte {
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		panic(err)
	}
	return b
}

func TestEmptyInbox(t *testing.T) {
	got := call(t, newH(t), alice, req(0x1B, u(alice)))
	if want := mustHex(hdrZ + "00000000 0000"); !bytes.Equal(got, want) {
		t.Fatalf("%x", got)
	}
}

func TestOneMessageListAndDetails(t *testing.T) {
	h := newH(t)
	props := mustHex("0100 0500 c4060000 0003486900")
	h.Store.Add(alice, Msg{Sender: 0x0009000000000001 << 0, Sent: 752198400, Flags: 0xFFFE07D1 - 0xFFFE07D1, Title: titleDash, Expire: 43200, Type: 8, Tag: "Friend", Subject: "Hi", Props: props}, 752198400)
	got := call(t, h, alice, req(0x1B, u(alice)))
	rec := got[hdrLen+6:]
	if len(got) != 130 || got[hdrLen+4] != 1 || len(rec) != 92 {
		t.Fatalf("list %x", got)
	}
	if !bytes.HasPrefix(rec[0x10:], mustHex("00a3d52c 01000000 00000000 d107feff c0a8 0d00 08 467269656e64")) {
		t.Fatalf("record %x", rec)
	}
	det := call(t, h, alice, req(0xF, u(alice, 1, 0, 0)))
	if want := append(append(mustHex(hdrZ+"00000000"), rec[:0x34]...), props...); !bytes.Equal(det, want) {
		t.Fatalf("details %x", det)
	}
}

func TestSendThenListDeleteFlags(t *testing.T) {
	h := newH(t)
	props := mustHex("0100 0500 c4060000 0003486900")
	f := binary.LittleEndian.AppendUint64(nil, alice)
	f = append(f, make([]byte, 8)...)              // context
	f = binary.LittleEndian.AppendUint32(f, 0)     // flags
	f = binary.LittleEndian.AppendUint32(f, 0)     // logon
	f = binary.LittleEndian.AppendUint16(f, 43200) // expire
	f = binary.LittleEndian.AppendUint16(f, uint16(len(props)))
	f = binary.LittleEndian.AppendUint16(f, 1) // n
	f = append(f, 8)
	f = append(f, make([]byte, 15)...)
	f = binary.LittleEndian.AppendUint64(f, bob)
	f = append(f, props...)
	got := call(t, h, alice, req(0x11, f))
	if want := mustHex(hdrZ + "00000000 0100 0200000000000900 00000000"); !bytes.Equal(got, want) {
		t.Fatalf("send reply %x", got)
	}
	if h.Store.Unread(bob, h.now()) != 1 {
		t.Fatal("unread")
	}
	list := call(t, h, bob, req(0x1B, u(bob)))
	if list[hdrLen+4] != 1 || string(list[hdrLen+6+0x25:hdrLen+6+0x2B]) != "Friend" {
		t.Fatalf("list %x", list)
	}
	// alice cannot read bob's inbox
	r := httptest.NewRequest("POST", Path, bytes.NewReader(req(0x1B, u(bob))))
	r.Header.Set(wire.UsersHeader, hex16(alice)+":acct")
	if w := httptest.NewRecorder(); func() int { h.ServeHTTP(w, r); return w.Code }() != 403 {
		t.Fatal("foreign inbox")
	}
	// set read flag, unread drops
	if got := call(t, h, bob, req(0x15, u(bob, 1, FlagRead, 0))); !bytes.Equal(got, mustHex(hdrZ+"00000000")) {
		t.Fatalf("flags %x", got)
	}
	if h.Store.Unread(bob, h.now()) != 0 {
		t.Fatal("still unread")
	}
	// delete with block flag, then it is gone
	if got := call(t, h, bob, req(0x10, u(bob, 1, 1))); !bytes.Equal(got, mustHex(hdrZ+"00000000")) {
		t.Fatalf("delete %x", got)
	}
	if got := call(t, h, bob, req(0x1B, u(bob))); len(got) != 38 {
		t.Fatalf("not empty %x", got)
	}
}

func TestLimitsAndExpiry(t *testing.T) {
	h := newH(t)
	for i := 0; i < 130; i++ {
		h.Store.Add(bob, Msg{Expire: 10, Sent: h.now()}, h.now())
	}
	if n := len(h.Store.List(bob, h.now())); n != 125 {
		t.Fatalf("cap %d", n)
	}
	if n := len(h.Store.List(bob, h.now()+601)); n != 0 {
		t.Fatalf("expiry %d", n)
	}
	if ok, _ := h.Store.Add(bob, Msg{Expire: 0}, h.now()); ok {
		t.Fatal("expire 0 stored")
	}
}

func TestInternalUnread(t *testing.T) {
	h := newH(t)
	h.Store.Add(bob, Msg{Expire: 10, Sent: h.now()}, h.now())
	ts := h.Internal("k")
	for key, want := range map[string]int{"": 403, "k": 200} {
		r := httptest.NewRequest("GET", "/internal/v1/unread?xuid="+hex16(bob), nil)
		r.Header.Set("X-Internal-Key", key)
		w := httptest.NewRecorder()
		ts.ServeHTTP(w, r)
		if w.Code != want || (want == 200 && w.Body.String() != `{"unread":1}`) {
			t.Fatalf("%q: %d %s", key, w.Code, w.Body)
		}
	}
	_ = http.StatusOK
}

func TestEraseDeletesInboxAndBlanksSent(t *testing.T) {
	st := NewMemoryStore()
	now := uint32(752198400)
	st.Add(alice, Msg{Sender: bob, Tag: "Bob", Sent: now, Expire: 60, Subject: "hi"}, now)
	st.Add(bob, Msg{Sender: alice, Tag: "Alice", Sent: now, Expire: 60, Subject: "yo"}, now)
	st.Add(bob, Msg{Sender: 0x0009000000000003, Tag: "Carol", Sent: now, Expire: 60}, now)
	n, err := st.Erase([]uint64{alice})
	if err != nil || n != 2 { // alice's inbox + one message she sent
		t.Fatalf("erase: %d %v", n, err)
	}
	if n, err := st.Erase([]uint64{alice}); err != nil || n != 0 {
		t.Fatalf("second erase: %d %v", n, err)
	}
	if len(st.List(alice, now)) != 0 {
		t.Fatal("inbox survived")
	}
	l := st.List(bob, now)
	if len(l) != 2 {
		t.Fatalf("bob's inbox: %+v", l)
	}
	for _, m := range l {
		if m.Subject == "yo" && (m.Sender != 0 || m.Tag != "") {
			t.Fatalf("sender kept: %+v", m)
		}
		if m.Tag == "Carol" && m.Sender == 0 {
			t.Fatal("other sender blanked")
		}
	}
}

func TestDeleteBlockSender(t *testing.T) {
	soc := &fakeSocial{}
	h := newH(t)
	h.Social = soc
	h.Store.Add(bob, Msg{Sender: alice, Sent: h.now(), Expire: 60, Type: 8, Tag: "Friend"}, h.now())

	// Social outage answers 503 and preserves the message in the inbox.
	soc.err = errors.New("core down")
	r := httptest.NewRequest("POST", Path, bytes.NewReader(req(0x10, u(bob, 1, 1))))
	r.Header.Set(wire.UsersHeader, hex16(bob)+":acct-bob")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", w.Code)
	}
	if len(h.Store.List(bob, h.now())) != 1 {
		t.Fatal("message deleted despite block failure")
	}

	// Once core recovers, delete blocks alice and removes the message.
	soc.err = nil
	r2 := httptest.NewRequest("POST", Path, bytes.NewReader(req(0x10, u(bob, 1, 1))))
	r2.Header.Set(wire.UsersHeader, hex16(bob)+":acct-bob")
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, r2)
	if w2.Code != http.StatusOK || !bytes.Equal(w2.Body.Bytes(), mustHex(hdrZ+"00000000")) {
		t.Fatalf("delete+block %d %x", w2.Code, w2.Body.Bytes())
	}
	if len(soc.blocks) != 1 || soc.blocks[0] != [2]string{"acct-bob", "acct-alice"} {
		t.Fatalf("blocks %+v", soc.blocks)
	}
	if len(h.Store.List(bob, h.now())) != 0 {
		t.Fatal("message still present")
	}

	// Self-sent and anonymised (Sender == 0) messages skip Social.Block on delete.
	h.Store.Add(bob, Msg{Sender: bob, Sent: h.now(), Expire: 60, Type: 8}, h.now())
	h.Store.Add(bob, Msg{Sender: 0, Sent: h.now(), Expire: 60, Type: 8}, h.now())
	for _, id := range []uint64{2, 3} {
		call(t, h, bob, req(0x10, u(bob, id, 1)))
	}
	if len(soc.blocks) != 1 {
		t.Fatalf("unexpected extra blocks: %+v", soc.blocks)
	}
}

func TestInternalDeliverAndRevoke(t *testing.T) {
	h := newH(t)
	ts := h.Internal("secret")

	// XAM Type-3 invite property table: 1 prop (0x0581 = 8-byte XNKID) + 8-byte blob.
	props := mustHex("0100 0800 81050000 0102030405060708")
	body := `{"sender":"` + hex16(alice) + `","sender_account":"acct-alice","recipients":["` + hex16(bob) + `","00090000000000ff"],"context":578437695752307201,"type":3,"props":"` + base64.StdEncoding.EncodeToString(props) + `"}`

	// Wrong key -> 403.
	r := httptest.NewRequest(http.MethodPost, "/internal/v1/deliver", strings.NewReader(body))
	r.Header.Set("X-Internal-Key", "wrong")
	w := httptest.NewRecorder()
	ts.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("wrong key: %d", w.Code)
	}

	// Deliver to bob (unknown 00ff skipped -> delivered:1).
	r = httptest.NewRequest(http.MethodPost, "/internal/v1/deliver", strings.NewReader(body))
	r.Header.Set("X-Internal-Key", "secret")
	w = httptest.NewRecorder()
	ts.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Body.String() != `{"delivered":1}` {
		t.Fatalf("deliver: %d %s", w.Code, w.Body.String())
	}
	msgs := h.Store.List(bob, h.now())
	if len(msgs) != 1 || msgs[0].Type != 3 || msgs[0].Tag != "Friend" || msgs[0].Context != 578437695752307201 || !bytes.Equal(msgs[0].Props, props) {
		t.Fatalf("stored invite: %+v", msgs)
	}
	if h.Store.Unread(bob, h.now()) != 1 {
		t.Fatal("invite not counted unread")
	}

	// Deliver a second invite with a different context, plus a personal message (type 8).
	h.Store.Add(bob, Msg{Sender: alice, Context: 99, Sent: h.now(), Expire: 60, Type: 3, Tag: "Friend"}, h.now())
	h.Store.Add(bob, Msg{Sender: alice, Context: 578437695752307201, Sent: h.now(), Expire: 60, Type: 8, Tag: "Friend"}, h.now())

	// Revoke only the first invite (type 3, matching context).
	rev := `{"sender":"` + hex16(alice) + `","recipients":["` + hex16(bob) + `"],"type":3,"context":578437695752307201}`
	r = httptest.NewRequest(http.MethodPost, "/internal/v1/revoke", strings.NewReader(rev))
	r.Header.Set("X-Internal-Key", "secret")
	w = httptest.NewRecorder()
	ts.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Body.String() != `{"revoked":1}` {
		t.Fatalf("revoke: %d %s", w.Code, w.Body.String())
	}
	remaining := h.Store.List(bob, h.now())
	if len(remaining) != 2 {
		t.Fatalf("remaining after revoke: %+v", remaining)
	}

	// Bad props rejected with 400.
	badBody := `{"sender":"` + hex16(alice) + `","recipients":["` + hex16(bob) + `"],"type":3,"props":"` + base64.StdEncoding.EncodeToString([]byte{1, 0}) + `"}`
	r = httptest.NewRequest(http.MethodPost, "/internal/v1/deliver", strings.NewReader(badBody))
	r.Header.Set("X-Internal-Key", "secret")
	w = httptest.NewRecorder()
	ts.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad props: %d", w.Code)
	}
}
