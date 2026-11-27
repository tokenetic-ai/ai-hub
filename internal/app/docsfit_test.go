package app

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/store"
)

// userTexts are the user messages of a request, the last one left out.
func userTexts(body map[string]any) []string {
	var out []string
	msgs := msgsOf(body)
	for _, m := range msgs[:len(msgs)-1] {
		if m["role"] == "user" {
			s, _ := m["content"].(string)
			out = append(out, s)
		}
	}
	return out
}

func TestLongRetrievalChatStaysWithinTheContext(t *testing.T) {
	const nctx = 2400
	rig, _ := newProjectRig(t, config.DocsConf{}, nil, nctx)
	rig.mu.Lock()
	rig.ctxWords = nctx // the model refuses more, as llama-server does
	rig.mu.Unlock()
	p := rig.mkProject(t, "Sea")
	var ids []string
	for _, f := range tideDocs(60) {
		ids = append(ids, rig.addDoc(t, p.ID, f).ID)
	}
	rig.waitIndexed(t, p.ID, ids...)
	_, b := rig.do(t, "POST", "/api/chats", map[string]any{"instance": "c", "project_id": p.ID})
	var c store.Chat
	json.Unmarshal(b, &c)
	questions := []string{"What does the perigee do to the tides?", "Tell me about the spinnaker downwind", "What about the bowline knot?",
		"Tell me about neap water", "And the canvas cloth?", "How do rope loops work?", "What is a twist in a rope?", "Back to the perigee tides"}
	stored := map[int]string{} // message seq → its stub
	steps, prev := 0, 0
	for i, q := range questions {
		st, body := rig.sendAndWait(t, c.ID, q)
		msgs := rig.detail(t, c.ID).Messages
		if v := msgs[len(msgs)-1].Variants[0]; v.Status != store.VariantDone {
			t.Fatalf("message %d: %s %s", i+1, v.Status, v.Error)
		}
		if n := promptWords(body); n > nctx {
			t.Fatalf("message %d: %d words for %d", i+1, n, nctx)
		}
		// The plan's prompt is the reply's prefix, stubs and all.
		if i > 0 {
			plans := rig.planBodies()
			if len(plans) != 1 {
				t.Fatalf("message %d: %d plans", i+1, len(plans))
			}
			pm, rm := msgsOf(plans[0]), msgsOf(body)
			if len(pm) != len(rm) || !reflect.DeepEqual(pm[:len(pm)-1], rm[:len(rm)-1]) {
				t.Errorf("message %d: the plan's prefix isn't the reply's", i+1)
			}
		}
		// A stub, once sent, stays; the passages stay stored with it.
		users := userTexts(body)
		now := 0
		for j, m := range msgs[:len(msgs)-2] {
			if m.Role != "user" {
				continue
			}
			var raw string
			rig.ws.Chats.Store.Db.QueryRow(`SELECT docs FROM messages WHERE id = ?`, m.ID).Scan(&raw)
			md := store.ParseMsgDocs(raw)
			if md == nil || md.Text == "" || len(md.Given) == 0 {
				t.Fatalf("message %d's passages: %s", j, raw)
			}
			sent := users[j/2]
			if md.Stub != "" {
				now++
				if !strings.HasPrefix(sent, md.Stub+"\n\n") {
					t.Errorf("message %d went without its stub:\n%s", j, sent)
				}
				if old, ok := stored[j]; ok && old != md.Stub {
					t.Errorf("message %d's stub changed", j)
				}
				stored[j] = md.Stub
			} else {
				if _, ok := stored[j]; ok {
					t.Errorf("message %d got its passages back", j)
				}
				if !strings.HasPrefix(sent, md.Text) {
					t.Errorf("message %d went without its passages", j)
				}
			}
		}
		if now != len(stored) {
			t.Fatalf("stubs: %d now, %d before", now, len(stored))
		}
		if st.Docs.Dropped != len(stored) {
			t.Errorf("message %d: dropped %d, %d stubs", i+1, st.Docs.Dropped, len(stored))
		}
		if len(stored) > prev {
			steps++
		}
		prev = len(stored)
	}
	t.Logf("%d stubs in %d steps", len(stored), steps)
	if len(stored) < 3 || steps == 0 || steps > len(questions)/2 {
		t.Fatalf("%d stubs in %d steps over %d messages", len(stored), steps, len(questions))
	}
	// The latest earlier passages are still there.
	_, body := rig.sendAndWait(t, c.ID, "And the rope loops again?")
	users := userTexts(body)
	if latest := users[len(users)-1]; !strings.HasPrefix(latest, "Passages from the project's sources") {
		t.Errorf("the latest earlier passages were left out:\n%s", latest)
	}
	// A regenerate sends the same conversation.
	msgs := rig.detail(t, c.ID).Messages
	rig.mu.Lock()
	rig.bodies = nil
	rig.mu.Unlock()
	if resp, b := rig.do(t, "POST", "/api/chats/"+c.ID+"/messages/"+msgs[len(msgs)-1].ID+"/regenerate", map[string]any{}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("regenerate: %d %s", resp.StatusCode, b)
	}
	rig.waitReply(t, c.ID)
	var again map[string]any
	rig.mu.Lock()
	for _, b := range rig.bodies {
		if b["stream"] == true {
			again = b
		}
	}
	rig.mu.Unlock()
	if !reflect.DeepEqual(msgsOf(again)[:len(msgsOf(body))-1], msgsOf(body)[:len(msgsOf(body))-1]) {
		t.Error("a regenerate changed the conversation")
	}

	// A chat outside a project is sent whole, and one over the context gets
	// a plain message, not a retry.
	plain := rig.newChat(t, `{}`)
	long := strings.Repeat("sea ", 600)
	for i := 0; i < 3; i++ {
		rig.sendAndWait(t, plain.ID, long)
	}
	_, pb := rig.sendAndWait(t, plain.ID, "short")
	if us := userTexts(pb); len(us) != 3 || strings.Count(us[0], "sea") != 600 {
		t.Errorf("the plain chat's turns: %d", len(us))
	}
	rig.sendAndWait(t, plain.ID, long)
	pm := rig.detail(t, plain.ID).Messages
	if v := pm[len(pm)-1].Variants[0]; v.Status != store.VariantError || !strings.HasPrefix(v.Error, "The conversation no longer fits this model's context (") {
		t.Errorf("over the context: %s %q", v.Status, v.Error)
	}
}
