package tools

import (
	"errors"
	"testing"
	"time"
)

func TestToolboxChatCooldownAndDedup(t *testing.T) {
	now := time.Date(2026, 12, 30, 17, 30, 0, 0, time.UTC)
	var sent []string
	var sendErr error

	tb := &Toolbox{
		chatNow: func() time.Time { return now },
		chatSendFn: func(msg string) error {
			if sendErr != nil {
				return sendErr
			}
			sent = append(sent, msg)
			return nil
		},
	}

	// Empty message is rejected without touching cooldown.
	if res := tb.Chat(map[string]any{"message": "   "}); res["ok"] != false || res["reason"] != "empty" {
		t.Fatalf("expected empty rejection, got %#v", res)
	}

	// Send failure must not consume cooldown.
	sendErr = errors.New("broken pipe")
	if res := tb.Chat(map[string]any{"message": "hello"}); res["ok"] != false {
		t.Fatalf("expected send error, got %#v", res)
	}
	sendErr = nil

	// First real message succeeds immediately.
	if res := tb.Chat(map[string]any{"message": "贴身就位，随时跟你动"}); res["ok"] != true {
		t.Fatalf("expected first chat to succeed, got %#v", res)
	}
	if len(sent) != 1 {
		t.Fatalf("expected 1 sent message, got %d", len(sent))
	}

	// 20s later without incoming chat: unsolicited cooldown blocks a different message.
	now = now.Add(20 * time.Second)
	res := tb.Chat(map[string]any{"message": "麦田种好了，下一步干嘛？"})
	if res["ok"] != false || res["reason"] != "chat_cooldown" {
		t.Fatalf("expected chat_cooldown at 20s, got %#v", res)
	}
	if retry, _ := res["retryAfterSec"].(int); retry != 40 {
		t.Fatalf("expected retryAfterSec=40, got %#v", res["retryAfterSec"])
	}

	// 65s after first chat (past unsolicited cooldown): duplicate message with punctuation variant is still blocked until 180s.
	now = now.Add(45 * time.Second)
	res = tb.Chat(map[string]any{"message": "贴身就位！随时跟你动。"})
	if res["ok"] != false || res["reason"] != "chat_duplicate_cooldown" {
		t.Fatalf("expected chat_duplicate_cooldown at 65s, got %#v", res)
	}

	// Different message at 65s succeeds.
	res = tb.Chat(map[string]any{"message": "麦田种好了，我去烤面包"})
	if res["ok"] != true {
		t.Fatalf("expected different message at 65s to succeed, got %#v", res)
	}

	// 5s later, another player speaks -> reply cooldown (15s) still prevents rapid ping-pong.
	now = now.Add(5 * time.Second)
	tb.NoteIncomingChat()
	res = tb.Chat(map[string]any{"message": "好的，马上过来"})
	if res["ok"] != false || res["reason"] != "chat_cooldown" {
		t.Fatalf("expected 15s reply cooldown at 5s, got %#v", res)
	}
	if retry, _ := res["retryAfterSec"].(int); retry != 10 {
		t.Fatalf("expected retryAfterSec=10, got %#v", res["retryAfterSec"])
	}

	// At 16s after last chat (with incoming chat), reply succeeds — even if text repeats previous message.
	now = now.Add(11 * time.Second)
	res = tb.Chat(map[string]any{"message": "麦田种好了，我去烤面包"})
	if res["ok"] != true {
		t.Fatalf("expected reply after 16s with incoming chat to succeed, got %#v", res)
	}
	if len(sent) != 3 {
		t.Fatalf("expected 3 sent messages total, got %d", len(sent))
	}
}
