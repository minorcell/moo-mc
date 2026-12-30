package tools

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
)

const (
	// chatReplyCooldown is the minimum interval between two public chat messages
	// even when another player sent a new message in between (prevents rapid AI ping-pong).
	chatReplyCooldown = 15 * time.Second
	// chatUnsolicitedCooldown is the minimum interval between two public chat messages
	// when no other player has spoken since our last message (prevents self-talk spam).
	chatUnsolicitedCooldown = 60 * time.Second
	// chatDuplicateCooldown blocks repeating the same (normalized) message while nobody
	// has replied since our last message.
	chatDuplicateCooldown = 180 * time.Second
)

func (tb *Toolbox) nowChat() time.Time {
	if tb.chatNow != nil {
		return tb.chatNow()
	}
	return time.Now()
}

// NoteIncomingChat records that another player spoke in public chat, allowing
// subsequent chat replies to use the shorter reply cooldown instead of the
// unsolicited cooldown.
func (tb *Toolbox) NoteIncomingChat() {
	tb.chatMu.Lock()
	tb.lastIncomingChatAt = tb.nowChat()
	tb.chatMu.Unlock()
}

func normalizeChatForDedup(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Chat sends a public in-game chat message with rate limiting and duplicate suppression.
func (tb *Toolbox) Chat(args map[string]any) map[string]any {
	msg := strings.TrimSpace(truncateRunes(strArg(args, "message"), 100))
	if msg == "" {
		return map[string]any{"ok": false, "reason": "empty"}
	}

	norm := normalizeChatForDedup(msg)
	now := tb.nowChat()

	tb.chatMu.Lock()
	lastAt := tb.lastChatAt
	lastNorm := tb.lastChatNorm
	lastIncoming := tb.lastIncomingChatAt
	tb.chatMu.Unlock()

	if !lastAt.IsZero() {
		elapsed := now.Sub(lastAt)
		if elapsed < 0 {
			elapsed = 0
		}
		hasNewIncoming := !lastIncoming.IsZero() && lastIncoming.After(lastAt)

		if !hasNewIncoming && norm != "" && norm == lastNorm && elapsed < chatDuplicateCooldown {
			retry := int(math.Ceil((chatDuplicateCooldown - elapsed).Seconds()))
			if retry < 1 {
				retry = 1
			}
			return map[string]any{
				"ok":            false,
				"reason":        "chat_duplicate_cooldown",
				"retryAfterSec": retry,
				"hint":          fmt.Sprintf("刚刚已经发过相同内容且期间无其他玩家回复，请勿复读（%d 秒后可重发）；请继续推进其他行动或静默等待。", retry),
			}
		}

		cooldown := chatUnsolicitedCooldown
		if hasNewIncoming {
			cooldown = chatReplyCooldown
		}
		if elapsed < cooldown {
			retry := int(math.Ceil((cooldown - elapsed).Seconds()))
			if retry < 1 {
				retry = 1
			}
			hint := fmt.Sprintf("公屏主动发言冷却中（还需 %d 秒），期间无其他玩家新消息时请勿反复刷屏；请继续执行行动或静默等待。", retry)
			if hasNewIncoming {
				hint = fmt.Sprintf("公屏发言冷却中（还需 %d 秒），请稍后再回复，避免公屏刷屏。", retry)
			}
			return map[string]any{
				"ok":            false,
				"reason":        "chat_cooldown",
				"retryAfterSec": retry,
				"hint":          hint,
			}
		}
	}

	var err error
	if tb.chatSendFn != nil {
		err = tb.chatSendFn(msg)
	} else if tb.Client != nil {
		err = tb.Client.SendChat(msg)
	} else {
		err = fmt.Errorf("chat client not connected")
	}
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}

	tb.chatMu.Lock()
	tb.lastChatAt = tb.nowChat()
	tb.lastChatNorm = norm
	tb.chatMu.Unlock()

	return map[string]any{"ok": true, "said": msg}
}
