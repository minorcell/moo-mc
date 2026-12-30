package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pk "github.com/Tnze/go-mc/net/packet"
	"github.com/minorcell/moo-mc/agent/internal/alert"
	"github.com/minorcell/moo-mc/agent/internal/brain"
	"github.com/minorcell/moo-mc/agent/internal/discord"
	"github.com/minorcell/moo-mc/agent/internal/maprender"
	"github.com/minorcell/moo-mc/agent/internal/motion"
	"github.com/minorcell/moo-mc/agent/internal/proto"
	"github.com/minorcell/moo-mc/agent/internal/rcon"
	"github.com/minorcell/moo-mc/agent/internal/tools"
	"github.com/minorcell/moo-mc/agent/internal/world"
)

type Config struct {
	MCAddr           string
	Username         string
	AuthPass         string
	BaseURL          string
	Model            string
	ReasoningEffort  string
	APIKey           string
	SessionID        string
	ThinkIntervalSec int
	IdleThrottle     bool
	IdleMinSec       int
	IdleMaxSec       int
	MaxContextTokens int
	InvincibleBuffs  bool
	RespawnInPlace   bool
	Goal             string
	DataDir          string
	DiscordToken     string
	DiscordChannelID string
	APIPort          int
	AdminPassword    string
	AlertSMTPHost    string
	AlertSMTPPort    int
	AlertSMTPUser    string
	AlertSMTPPass    string
	AlertFrom        string
	AlertTo          []string
	AlertCooldownMin int
}

type LogEntry struct {
	TS    string `json:"ts"`
	Level string `json:"level"`
	Msg   string `json:"msg"`
}

type GameChatMsg struct {
	ID     uint64 `json:"id"`
	TS     int64  `json:"ts"`
	Sender string `json:"sender,omitempty"`
	Text   string `json:"text"`
	Kind   string `json:"kind,omitempty"` // "chat" | "self" | "sys"
}

type MooAgent struct {
	cfg      Config
	rcon     *rcon.Client
	marks    *tools.MarkStore
	todos    *tools.TodoStore
	contacts *tools.ContactStore
	brain      *brain.Brain
	discord    *discord.Bot
	alerter    *alert.Notifier
	adminGuard *adminGuard

	mu                 sync.RWMutex
	world              *world.World
	client             *proto.Client
	ctrl               *motion.Controller
	toolbox            *tools.Toolbox
	online             bool
	onlineSince        time.Time
	offlineSince       time.Time
	lastBrainOKAt      time.Time
	idleSleepingUntil  time.Time
	consecutiveLLMErrs int
	paused             bool
	currentAction string
	logs          []LogEntry
	gameChats     []GameChatMsg
	gameChatSeq   uint64
	pendingInputs []string
	recentSummary []string
	telemetry     rcon.Telemetry
	triggerCh     chan struct{}
	lastIMAt              time.Time
	lastWebViewAt         time.Time
	lastHurtEventAt       time.Time
	lastGameChatInterrupt map[string]time.Time
	viewMu          sync.Mutex
	viewCache     map[string]cachedView
	streams       *streamHub
	webViewers    atomic.Int32
	configModTime time.Time
}

type cachedView struct {
	png []byte
	at  time.Time
}

func (a *MooAgent) nearbyHostilesBrief(w *world.World, radius float64) string {
	if w == nil {
		return "无"
	}
	w.Mu.RLock()
	defer w.Mu.RUnlock()
	px, py, pz := w.X, w.Y, w.Z
	type hItem struct {
		desc string
		d    float64
	}
	var list []hItem
	for _, e := range w.Entities {
		if e == nil || e.ID == w.EntityID {
			continue
		}
		if !world.HostileNames[e.TypeName] && e.TypeName != "ender_dragon" {
			continue
		}
		dx, dy, dz := e.X-px, e.Y-py, e.Z-pz
		d := math.Sqrt(dx*dx + dy*dy + dz*dz)
		if d <= radius {
			list = append(list, hItem{
				desc: fmt.Sprintf("%s@[%d,%d,%d](%.1fm)", e.TypeName, int(math.Floor(e.X)), int(math.Floor(e.Y)), int(math.Floor(e.Z)), d),
				d:    d,
			})
		}
	}
	if len(list) == 0 {
		return "附近12格未见近身敌对生物（可能是远程箭矢/坠落/窒息/火焰伤害）"
	}
	sort.Slice(list, func(i, j int) bool { return list[i].d < list[j].d })
	if len(list) > 5 {
		list = list[:5]
	}
	parts := make([]string, len(list))
	for i, it := range list {
		parts[i] = it.desc
	}
	return strings.Join(parts, ", ")
}

func (a *MooAgent) enqueueInput(line string) {
	a.mu.Lock()
	a.pendingInputs = append(a.pendingInputs, line)
	paused := a.paused
	a.mu.Unlock()

	a.brain.ClearRecentToolSigs()
	if !paused {
		select {
		case a.triggerCh <- struct{}{}:
		default:
		}
	}
}

func (a *MooAgent) enqueuePlayerChat(sender, body string) {
	s := strings.TrimSpace(sender)
	if s == "" ||
		strings.EqualFold(s, a.cfg.Username) ||
		strings.EqualFold(s, "Rcon") ||
		strings.EqualFold(s, "Server") ||
		strings.HasPrefix(s, "[") {
		return
	}
	a.Log("CHAT", fmt.Sprintf("[游戏公屏] <%s> %s", s, body))
	a.mu.Lock()
	tb := a.toolbox
	a.mu.Unlock()
	if tb != nil {
		tb.NoteIncomingChat()
	}
	if a.shouldInterruptForGameChat(s, body) {
		a.bumpChatSeq()
	}
	a.enqueueInput(fmt.Sprintf("[游戏公屏] %s：%s", s, body))
}

// shouldInterruptForGameChat rate-limits mid-action tool interruptions per sender so two
// chatty agents/players in public chat cannot ping-pong interrupt each other's dig/go/build.
func (a *MooAgent) shouldInterruptForGameChat(sender, body string) bool {
	key := strings.ToLower(strings.TrimSpace(sender))
	now := time.Now()
	cooldown := 45 * time.Second
	if strings.ContainsAny(body, "?？") {
		cooldown = 15 * time.Second
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lastGameChatInterrupt == nil {
		a.lastGameChatInterrupt = make(map[string]time.Time)
	}
	if prev, ok := a.lastGameChatInterrupt[key]; ok && now.Sub(prev) < cooldown {
		return false
	}
	a.lastGameChatInterrupt[key] = now
	return true
}

func (a *MooAgent) recordGameChat(sender, text, kind string) {
	text = strings.TrimSpace(text)
	sender = strings.TrimSpace(sender)
	if text == "" {
		return
	}
	nowMs := time.Now().UnixMilli()
	a.mu.Lock()
	defer a.mu.Unlock()
	// Deduplicate when server echoes both SystemChat and PlayerChat within 800ms.
	if n := len(a.gameChats); n > 0 {
		last := a.gameChats[n-1]
		if last.Sender == sender && last.Text == text && nowMs-last.TS < 800 {
			return
		}
	}
	a.gameChatSeq++
	a.gameChats = append(a.gameChats, GameChatMsg{
		ID:     a.gameChatSeq,
		TS:     nowMs,
		Sender: sender,
		Text:   text,
		Kind:   kind,
	})
	if len(a.gameChats) > 24 {
		a.gameChats = a.gameChats[len(a.gameChats)-24:]
	}
}

func (a *MooAgent) gameChatsSince(sinceID uint64) ([]GameChatMsg, uint64) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.gameChatSeq <= sinceID || len(a.gameChats) == 0 {
		return nil, a.gameChatSeq
	}
	out := make([]GameChatMsg, 0, len(a.gameChats))
	for _, m := range a.gameChats {
		if m.ID > sinceID {
			out = append(out, m)
		}
	}
	return out, a.gameChatSeq
}

func (a *MooAgent) bumpChatSeq() {
	a.mu.RLock()
	w := a.world
	a.mu.RUnlock()
	if w != nil {
		w.Mu.Lock()
		w.ChatSeq++
		w.Mu.Unlock()
	}
}

func (a *MooAgent) enqueueIMMessage(platform, userID, chatID, chatType, displayName, body string) {
	a.mu.Lock()
	a.lastIMAt = time.Now()
	a.mu.Unlock()
	a.contacts.RecordInbound(userID, chatID, chatType, displayName)
	scope := platform + "私聊"
	if chatType == "group" {
		scope = platform + "群聊"
		if platform == "Discord" {
			scope = "Discord频道"
		}
	}
	name := a.contacts.ResolveName(userID)
	if name == "" && displayName != "" {
		name = displayName
	}
	var header string
	if name != "" {
		header = fmt.Sprintf("[%s | %s (user_id=%s, chat_id=%s)]", scope, name, userID, chatID)
	} else {
		header = fmt.Sprintf("[%s | 未绑定用户 (user_id=%s, chat_id=%s)]", scope, userID, chatID)
	}
	a.Log("CHAT", fmt.Sprintf("%s %s", header, body))
	a.bumpChatSeq()
	a.enqueueInput(fmt.Sprintf("%s：%s", header, body))
}

func New(cfg Config) *MooAgent {
	dataDir := cfg.DataDir
	if dataDir == "" {
		dataDir = "/tmp/moo-agent-data"
	}
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		dataDir = "/tmp"
	}
	cfg.DataDir = dataDir
	cfg.IdleThrottle = true
	a := &MooAgent{
		cfg:           cfg,
		rcon:          rcon.NewFromEnv(),
		marks:         tools.NewMarkStore(filepath.Join(dataDir, "marks.json")),
		todos:         tools.NewTodoStore(filepath.Join(dataDir, "todos.json")),
		contacts:      tools.NewContactStore(filepath.Join(dataDir, "contacts.json")),
		currentAction: "初始化中",
		telemetry:     rcon.Telemetry{Production: []rcon.ProductionItem{}},
		triggerCh:     make(chan struct{}, 4),
		streams:       newStreamHub(),
		adminGuard:    newAdminGuard(),
	}
	a.brain = brain.New(brain.Config{
		BaseURL:          cfg.BaseURL,
		Model:            cfg.Model,
		ReasoningEffort:  cfg.ReasoningEffort,
		APIKey:           cfg.APIKey,
		SessionID:        cfg.SessionID,
		MaxContextTokens: cfg.MaxContextTokens,
		MemoryPath:       filepath.Join(dataDir, "memory.json"),
		OnLog:            a.Log,
	})
	a.brain.SetTodoProvider(a.todos.RenderForPrompt)
	a.brain.SetMarkProvider(a.marks.RenderForPrompt)
	a.brain.SetMilestoneProvider(a.renderMilestones)
	a.ensureAndLoadRuntimeConfig()
	cooldown := time.Duration(cfg.AlertCooldownMin) * time.Minute
	if cooldown <= 0 {
		cooldown = 30 * time.Minute
	}
	a.alerter = alert.New(alert.Config{
		SMTPHost: cfg.AlertSMTPHost,
		SMTPPort: cfg.AlertSMTPPort,
		SMTPUser: cfg.AlertSMTPUser,
		SMTPPass: cfg.AlertSMTPPass,
		From:     cfg.AlertFrom,
		To:       cfg.AlertTo,
		Cooldown: cooldown,
		OnLog:    a.Log,
	})
	if a.alerter.Enabled() {
		a.Log("SYS", fmt.Sprintf("邮件告警已启用 -> %s (SMTP %s:%d, 冷却 %v)", strings.Join(cfg.AlertTo, ","), cfg.AlertSMTPHost, cfg.AlertSMTPPort, cooldown))
	}
	if cfg.DiscordToken != "" {
		a.discord = discord.New(discord.Config{
			Token:            cfg.DiscordToken,
			AllowedChannelID: cfg.DiscordChannelID,
			InboxDir:         filepath.Join(dataDir, "inbox"),
			OnLog:            a.Log,
			OnMessage: func(userID, chatID, chatType, displayName, text string) {
				a.enqueueIMMessage("Discord", userID, chatID, chatType, displayName, text)
			},
		})
	}
	return a
}

func (a *MooAgent) renderMilestones() string {
	a.mu.RLock()
	w := a.world
	a.mu.RUnlock()
	if w == nil {
		return ""
	}
	w.Mu.RLock()
	dim := strings.TrimPrefix(w.Dimension, "minecraft:")
	if dim == "" {
		dim = "overworld"
	}
	exp := w.ExpLevel
	var armor []string
	for _, slot := range []int{5, 6, 7, 8} {
		if w.Inv[slot].Count > 0 && w.Inv[slot].Name != "" {
			armor = append(armor, w.Inv[slot].Name)
		}
	}
	w.Mu.RUnlock()
	var parts []string
	parts = append(parts, fmt.Sprintf("维度=%s, 等级=%d, 已探区块=%d", dim, exp, w.VisitedChunkCount()))
	if len(armor) > 0 {
		parts = append(parts, "护甲=["+strings.Join(armor, ",")+"]")
	}
	return strings.Join(parts, "；")
}

func (a *MooAgent) Log(level, msg string) {
	entry := LogEntry{
		TS:    time.Now().UTC().Format(time.RFC3339),
		Level: level,
		Msg:   msg,
	}
	a.mu.Lock()
	a.logs = append(a.logs, entry)
	if len(a.logs) > 150 {
		a.logs = a.logs[len(a.logs)-150:]
	}
	a.mu.Unlock()
	log.Printf("[%s] %s", level, msg)
}

func (a *MooAgent) Run(ctx context.Context) {
	go a.startAPIServer(ctx)
	go a.pollTelemetryLoop(ctx)
	go a.watchdogLoop(ctx)
	if a.discord != nil {
		go a.discord.Run(ctx)
	}

	for {
		if ctx.Err() != nil {
			return
		}
		a.connectAndServe(ctx)
		if ctx.Err() != nil {
			return
		}
		a.mu.Lock()
		a.online = false
		if a.offlineSince.IsZero() {
			a.offlineSince = time.Now()
		}
		a.currentAction = "断线重连中..."
		a.mu.Unlock()
		a.Log("SYS", "连接断开，12秒后重连...")
		select {
		case <-ctx.Done():
			return
		case <-time.After(12 * time.Second):
		}
	}
}

func (a *MooAgent) connectAndServe(parentCtx context.Context) {
	a.Log("SYS", fmt.Sprintf("直连 %s -> %s (MC %s / Protocol %d)...", a.cfg.Username, a.cfg.MCAddr, proto.MCVersion, proto.ProtocolVersion))
	w := world.New()

	var (
		client        *proto.Client
		authMu        sync.Mutex
		lastAuthAt    time.Time
		lastRespawnAt time.Time
		recentDeaths  []time.Time
	)
	triggerRespawn := func(reason string) {
		now := time.Now()
		authMu.Lock()
		if !lastRespawnAt.IsZero() && now.Sub(lastRespawnAt) < 3*time.Second {
			authMu.Unlock()
			return
		}
		lastRespawnAt = now
		kept := recentDeaths[:0]
		for _, ts := range recentDeaths {
			if now.Sub(ts) <= 90*time.Second {
				kept = append(kept, ts)
			}
		}
		recentDeaths = append(kept, now)
		deathLoop := len(recentDeaths) >= 2
		authMu.Unlock()
		a.Log("WARN", reason)
		w.Mu.Lock()
		w.DeathSeq++
		deathX, deathY, deathZ := w.X, w.Y, w.Z
		deathDim := w.Dimension
		deathBlk := w.GetBlockNameLocked(int(math.Floor(deathX)), int(math.Floor(deathY)), int(math.Floor(deathZ)))
		deathBelow := w.GetBlockNameLocked(int(math.Floor(deathX)), int(math.Floor(deathY))-1, int(math.Floor(deathZ)))
		hostileNearby := false
		for _, e := range w.Entities {
			if e == nil || e.ID == w.EntityID {
				continue
			}
			if !world.HostileNames[e.TypeName] && e.TypeName != "ender_dragon" {
				continue
			}
			dx, dy, dz := e.X-deathX, e.Y-deathY, e.Z-deathZ
			if dx*dx+dy*dy+dz*dz <= 14*14 {
				hostileNearby = true
				break
			}
		}
		w.Mu.Unlock()
		if deathDim == "" {
			deathDim = "minecraft:overworld"
		} else if !strings.Contains(deathDim, ":") {
			deathDim = "minecraft:" + deathDim
		}
		a.mu.RLock()
		ctl := a.ctrl
		inPlace := a.cfg.RespawnInPlace
		a.mu.RUnlock()
		if ctl != nil {
			ctl.Stop()
		}
		go func(c *proto.Client) {
			time.Sleep(250 * time.Millisecond)
			if c != nil {
				_ = c.SendRespawn()
			}
			time.Sleep(600 * time.Millisecond)
			if inPlace && a.rcon != nil && a.rcon.Password != "" {
				unsafeTerrain := deathY < -60 || deathBlk == "lava" || deathBelow == "lava" || deathBlk == "fire" || deathBlk == "soul_fire"
				switch {
				case unsafeTerrain:
					a.Log("WARN", "死亡位置为岩浆/火焰/虚空，跳过原地重生以防死循环，已回出生点/床边。")
				case hostileNearby || deathLoop:
					a.Log("WARN", fmt.Sprintf("死亡点附近有敌对生物或短时间连续死亡（hostile=%v, loop=%v），跳过原地重生，已回出生点/床边。", hostileNearby, deathLoop))
				default:
					cmd := fmt.Sprintf("execute in %s run tp %s %.2f %.2f %.2f", deathDim, a.cfg.Username, deathX, deathY, deathZ)
					if _, err := a.rcon.ExecOne(cmd); err == nil {
						a.Log("SYS", fmt.Sprintf("已自动原地重生于 %s (%.1f, %.1f, %.1f)", deathDim, deathX, deathY, deathZ))
					}
				}
			}
			time.Sleep(300 * time.Millisecond)
			a.applyInvincibleBuffs()
			w.Mu.RLock()
			rx, ry, rz := int(math.Floor(w.X)), int(math.Floor(w.Y)), int(math.Floor(w.Z))
			rdim := strings.TrimPrefix(w.Dimension, "minecraft:")
			rhp := world.DisplayHP(w.Health)
			w.Mu.RUnlock()
			a.enqueueInput(fmt.Sprintf("[紧急警报] 你刚才已死亡并重生于 %s (%d,%d,%d)，当前 HP=%d，附近敌对生物：%s。请先确认周围安全或反击/撤退。", rdim, rx, ry, rz, rhp, a.nearbyHostilesBrief(w, 12)))
		}(client)
	}

	handlers := proto.Handlers{
		OnLogin: func(entityID int32) {
			w.Mu.Lock()
			w.EntityID = entityID
			w.Mu.Unlock()
			a.Log("SYS", fmt.Sprintf("%s 已直连进入世界! entityID=%d", a.cfg.Username, entityID))
			go func() {
				time.Sleep(1500 * time.Millisecond)
				a.applyInvincibleBuffs()
			}()
		},
		OnPlayerPosition: func(pos proto.PlayerPos) {
			a.mu.RLock()
			ctl := a.ctrl
			a.mu.RUnlock()
			if ctl != nil {
				ctl.OnServerPosition(pos.X, pos.Y, pos.Z, pos.Yaw, pos.Pitch)
			} else {
				w.Mu.Lock()
				w.PositionReady = true
				w.LastTeleportAt = time.Now()
				w.X, w.Y, w.Z = pos.X, pos.Y, pos.Z
				w.VX, w.VY, w.VZ = 0, 0, 0
				w.Yaw, w.Pitch = pos.Yaw, pos.Pitch
				w.OnGround = false
				w.Mu.Unlock()
			}
		},
		GetLivePos: func() (float64, float64, float64, float32, float32) {
			w.Mu.RLock()
			defer w.Mu.RUnlock()
			return w.X, w.Y, w.Z, w.Yaw, w.Pitch
		},
		OnHealth: func(h proto.HealthState) {
			w.Mu.Lock()
			prevHP := w.Health
			w.Health = h.Health
			w.Food = h.Food
			w.Saturation = h.Saturation
			damaged := h.Health < prevHP && h.Health > 0
			if damaged {
				w.DamageSeq++
				w.RecordDamageSampleLocked(prevHP - h.Health)
			}
			px, py, pz := int(math.Floor(w.X)), int(math.Floor(w.Y)), int(math.Floor(w.Z))
			airNow := w.Air
			onFireNow := w.OnFire
			attackerID := w.LastDamageAttackerID
			dmgRecent := time.Since(w.LastDamageAt) <= 2*time.Second
			attackerName := ""
			if dmgRecent && attackerID != 0 {
				if e, ok := w.Entities[attackerID]; ok && e != nil {
					if e.PlayerName != "" {
						attackerName = e.PlayerName
					} else {
						attackerName = e.TypeName
					}
				}
			}
			w.Mu.Unlock()
			if damaged {
				a.mu.Lock()
				shouldNotify := time.Since(a.lastHurtEventAt) >= 1500*time.Millisecond || h.Health <= 6
				if shouldNotify {
					a.lastHurtEventAt = time.Now()
				}
				a.mu.Unlock()
				if shouldNotify {
					feetBlk := w.GetBlockName(px, py, pz)
					eyeBlk := w.GetBlockName(px, int(math.Floor(float64(py)+1.62)), pz)
					var causeDesc string
					switch {
					case attackerName != "":
						causeDesc = fmt.Sprintf("被 %s 攻击", attackerName)
					case airNow <= 0 && (world.IsLiquid(eyeBlk) || world.IsLiquid(feetBlk)):
						causeDesc = "水中溺水（氧气耗尽，请立刻上浮呼吸）"
					case feetBlk == "lava" || eyeBlk == "lava":
						causeDesc = "掉入熔岩灼伤（请立刻离开熔岩或倒水）"
					case onFireNow:
						causeDesc = "身体着火灼伤"
					default:
						causeDesc = fmt.Sprintf("受到伤害（附近敌对生物：%s）", a.nearbyHostilesBrief(w, 12))
					}
					a.enqueueInput(fmt.Sprintf("[紧急警报] %s，HP %.0f -> %.0f（-%.0f），位置 (%d,%d,%d)。请立即应对。", causeDesc, prevHP, h.Health, prevHP-h.Health, px, py, pz))
				} else {
					select {
					case a.triggerCh <- struct{}{}:
					default:
					}
				}
			}
			if h.Health <= 0 && prevHP > 0 && client != nil {
				triggerRespawn("生命值归零，250ms 后自动重生...")
			}
		},
		OnCombatKill: func(deathMsg string) {
			w.Mu.Lock()
			w.LastDeathMsg = deathMsg
			w.LastDeathAt = time.Now()
			w.Mu.Unlock()
			if client != nil {
				if deathMsg != "" {
					triggerRespawn("收到死亡通知（" + deathMsg + "），自动重生...")
				} else {
					triggerRespawn("收到死亡通知，自动重生...")
				}
			}
		},
		OnWinGame: func() {
			if client != nil {
				a.Log("SYS", "触发终末之诗（末地返回传送门），自动跳过字幕返回主世界...")
				go func(c *proto.Client) {
					time.Sleep(250 * time.Millisecond)
					_ = c.SendRespawn()
					time.Sleep(1200 * time.Millisecond)
					a.applyInvincibleBuffs()
				}(client)
			}
		},
		OnSystemChat: func(msg string, overlay bool) {
			if msg == "" {
				return
			}
			if overlay {
				w.Mu.Lock()
				w.LastOverlayMsg = msg
				w.LastOverlayAt = time.Now()
				w.Mu.Unlock()
				return
			}
			lower := strings.ToLower(msg)
			if a.cfg.AuthPass != "" && client != nil {
				var authCmd string
				var authLog string
				authMu.Lock()
				if time.Since(lastAuthAt) >= 4*time.Second {
					if strings.Contains(lower, "/register") || strings.Contains(lower, "registerrequired") {
						lastAuthAt = time.Now()
						authLog = "EasyAuth 请求注册 -> /register"
						authCmd = "register " + a.cfg.AuthPass + " " + a.cfg.AuthPass
					} else if strings.Contains(lower, "/login") || strings.Contains(lower, "enterpassword") || strings.Contains(lower, "loginrequired") {
						lastAuthAt = time.Now()
						authLog = "EasyAuth 请求登录 -> /login"
						authCmd = "login " + a.cfg.AuthPass
					}
				}
				authMu.Unlock()
				if authCmd != "" {
					a.Log("AUTH", authLog)
					_ = client.SendCommand(authCmd)
				}
			}
			// Forward player chat "<Player> message" to pendingInputs and record for dashboard HUD chat overlay
			isAuthNoise := strings.Contains(lower, "/login") || strings.Contains(lower, "/register") ||
				strings.Contains(lower, "easyauth") || strings.Contains(lower, "password") ||
				strings.Contains(lower, "registerrequired") || strings.Contains(lower, "loginrequired")
			if strings.HasPrefix(msg, "<") {
				if idx := strings.Index(msg, "> "); idx > 1 {
					sender := strings.TrimSpace(msg[1:idx])
					body := strings.TrimSpace(msg[idx+2:])
					if sender != "" && body != "" {
						if strings.EqualFold(sender, a.cfg.Username) {
							a.recordGameChat(sender, body, "self")
						} else {
							a.recordGameChat(sender, body, "chat")
							a.enqueuePlayerChat(sender, body)
						}
					}
				}
			} else if !isAuthNoise && !strings.HasPrefix(msg, "[Rcon") && !strings.HasPrefix(lower, "chat.type.admin") && !strings.Contains(lower, "[rcon") {
				a.recordGameChat("", msg, "sys")
			}
		},
		OnPlayerChat: func(sender, msg string) {
			if sender == "" || msg == "" {
				return
			}
			if strings.EqualFold(sender, a.cfg.Username) {
				a.recordGameChat(sender, msg, "self")
				return
			}
			a.recordGameChat(sender, msg, "chat")
			a.enqueuePlayerChat(sender, msg)
		},
		OnRawPacket: func(p pk.Packet) {
			w.HandlePacket(p)
		},
	}

	var err error
	client, err = proto.DialAndJoin(parentCtx, a.cfg.MCAddr, a.cfg.Username, handlers, false)
	if err != nil {
		a.Log("ERR", "连接失败: "+err.Error())
		return
	}
	defer client.Close()

	var imBackend tools.IMBackend
	if a.discord != nil {
		imBackend = a.discord
	}
	ctrl := motion.NewController(client, w)
	w.LoadVisitedChunks(filepath.Join(a.cfg.DataDir, "visited_chunks.json"))
	defer w.SaveVisitedChunks()
	timers := tools.NewTimerStore(func(label string) {
		a.Log("SYS", "[TIMER] 定时提醒触发: "+label)
		a.enqueueInput(fmt.Sprintf("[定时提醒到点] %s", label))
	})
	defer timers.StopAll()
	tb := &tools.Toolbox{
		Client:    client,
		World:     w,
		Ctrl:      ctrl,
		RCON:      a.rcon,
		Marks:     a.marks,
		Todos:     a.todos,
		Timers:    timers,
		Contacts:  a.contacts,
		IMBackend: imBackend,
		Username:  a.cfg.Username,
		OnAction: func(label string) {
			a.mu.Lock()
			a.currentAction = label
			a.mu.Unlock()
		},
	}
	ctrl.SetBlockOps(tb.BlockOps())
	ctrl.SetTickReflex(a.newTickReflex(tb))

	a.mu.Lock()
	a.world = w
	a.client = client
	a.ctrl = ctrl
	a.toolbox = tb
	a.online = true
	a.onlineSince = time.Now()
	a.offlineSince = time.Time{}
	a.lastBrainOKAt = time.Now()
	a.currentAction = "已进服就绪"
	a.mu.Unlock()
	if a.alerter != nil {
		a.alerter.Resolve("mc_offline", "MC 服务器连接已恢复", fmt.Sprintf("已重新直连 %s", a.cfg.MCAddr))
	}

	sessionCtx, cancel := context.WithCancel(parentCtx)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		ctrl.Run(sessionCtx)
	}()

	// Synchronously populate real Inventory + equipment BEFORE thinkLoop starts
	// so the very first observe never sees a false empty inventory after reconnect!
	syncInvOnce := func() {
		if a.rcon == nil || a.rcon.Password == "" {
			return
		}
		if res, err := a.rcon.Exec(map[string]string{
			"inv": "data get entity " + a.cfg.Username + " Inventory",
			"eq":  "data get entity " + a.cfg.Username + " equipment",
		}); err == nil {
			if raw := res["inv"]; raw != "" {
				w.SyncInventoryFromSNBT(raw)
			}
			if raw := res["eq"]; raw != "" {
				w.SyncEquipmentFromSNBT(raw)
			}
		}
	}
	syncInvOnce()
	// EasyAuth may hide inventory briefly until /login completes; retry briefly before thinkLoop starts.
	for i := 0; i < 5 && len(w.InvSummary()) == 0; i++ {
		select {
		case <-sessionCtx.Done():
			break
		case <-time.After(500 * time.Millisecond):
		}
		syncInvOnce()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-sessionCtx.Done():
				return
			case <-time.After(20 * time.Second):
			}
			syncInvOnce()
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		a.reflexLoop(sessionCtx, tb)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		a.thinkLoop(sessionCtx, tb)
	}()

	if err := client.RunPlay(sessionCtx); err != nil && parentCtx.Err() == nil {
		a.Log("WARN", "Play 会话结束: "+err.Error())
	}

	cancel()
	_ = client.Close()
	a.mu.Lock()
	a.online = false
	a.client = nil
	a.ctrl = nil
	a.toolbox = nil
	a.mu.Unlock()
	wg.Wait()
}

func (a *MooAgent) thinkLoop(ctx context.Context, tb *tools.Toolbox) {
	// Wait up to 8s after join for EasyAuth + PositionReady + initial chunks
	readyDeadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(readyDeadline) {
		tb.World.Mu.RLock()
		ready := tb.World.PositionReady && tb.World.ChunksLoaded > 0
		tb.World.Mu.RUnlock()
		if ready {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
	}

	playerRetries := 0
	continuingTools := false
	idleBurstSteps := 0
	for {
		if ctx.Err() != nil {
			return
		}
		a.reloadRuntimeConfigIfChanged()
		a.mu.RLock()
		paused := a.paused
		interval := a.cfg.ThinkIntervalSec
		apiKey := a.cfg.APIKey
		a.mu.RUnlock()

		if paused {
			a.mu.Lock()
			a.currentAction = "已暂停"
			a.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-a.triggerCh:
			case <-time.After(2 * time.Second):
			}
			continue
		}
		if apiKey == "" {
			a.mu.Lock()
			a.currentAction = "未配置 API Key"
			a.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-time.After(30 * time.Second):
			}
			continue
		}

		// Single flat step loop: drain any new messages every step, no artificial turn modes or preemption.
		a.mu.Lock()
		queued := a.pendingInputs
		if len(queued) > 5 {
			queued = queued[:5]
			a.pendingInputs = a.pendingInputs[5:]
		} else {
			a.pendingInputs = nil
		}
		a.mu.Unlock()

		// Only call tb.Heartbeat() when pulse will actually be sent to the LLM,
		// so reflexEvents are NEVER silently drained and discarded during continuingTools!
		var userInput string
		if len(queued) > 0 {
			pulseJSON, _ := json.Marshal(tb.Heartbeat())
			userInput = fmt.Sprintf("状态：%s\n收到消息：\n%s", string(pulseJSON), strings.Join(queued, "\n"))
		} else if !continuingTools {
			pulseJSON, _ := json.Marshal(tb.Heartbeat())
			userInput = fmt.Sprintf("状态：%s", string(pulseJSON))
		}

		reply, calledTools, err := a.brain.Step(ctx, userInput, tb)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			continuingTools = false
			a.Log("ERR", "Loop 执行异常: "+err.Error())
			low := strings.ToLower(err.Error())
			a.mu.Lock()
			a.consecutiveLLMErrs++
			errCount := a.consecutiveLLMErrs
			curModel := a.cfg.Model
			a.mu.Unlock()
			if a.alerter != nil {
				isQuotaOrAuth := strings.Contains(low, "http 429") ||
					strings.Contains(low, "http 402") ||
					strings.Contains(low, "http 401") ||
					strings.Contains(low, "http 403") ||
					strings.Contains(low, "quota") ||
					strings.Contains(low, "insufficient") ||
					strings.Contains(low, "balance") ||
					strings.Contains(low, "rate limit") ||
					strings.Contains(low, "limit exceeded")
				if isQuotaOrAuth {
					a.alerter.Trigger("llm_quota", "LLM 额度耗尽或限流报错",
						fmt.Sprintf("模型: %s\n连续失败次数: %d\n错误信息: %s\n\n建议：检查 OpenCode Go 额度或在 agent-data/config.json 切换其他模型（热加载无需重启）。", curModel, errCount, err.Error()))
				} else if errCount >= 5 {
					a.alerter.Trigger("llm_error", fmt.Sprintf("LLM 连续报错 %d 次", errCount),
						fmt.Sprintf("模型: %s\n连续失败次数: %d\n最近错误: %s", curModel, errCount, err.Error()))
				}
			}
			if !errors.Is(err, context.DeadlineExceeded) &&
				(strings.Contains(low, "http 400") ||
					strings.Contains(low, "context_length") ||
					strings.Contains(low, "maximum context") ||
					strings.Contains(low, "too many tokens") ||
					(strings.Contains(low, "llm http") && (strings.Contains(low, "context") || strings.Contains(low, "length") || strings.Contains(low, "token")))) {
				a.brain.ClearHistory()
				a.Log("WARN", "检测到上下文格式或长度错误，已清空历史重试")
			}
			// Re-enqueue player messages on transient error so user chat is never silently dropped.
			if len(queued) > 0 && playerRetries < 2 {
				playerRetries++
				a.mu.Lock()
				a.pendingInputs = append(queued, a.pendingInputs...)
				a.mu.Unlock()
			} else {
				playerRetries = 0
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
			continue
		}
		a.mu.Lock()
		a.lastBrainOKAt = time.Now()
		a.consecutiveLLMErrs = 0
		curModel := a.cfg.Model
		a.mu.Unlock()
		if a.alerter != nil {
			a.alerter.Resolve("llm_quota", "LLM 调用已恢复正常", fmt.Sprintf("当前模型: %s", curModel))
			a.alerter.Resolve("llm_error", "LLM 调用已恢复正常", fmt.Sprintf("当前模型: %s", curModel))
			a.alerter.Resolve("agent_stall", "Agent 思考循环已恢复正常", fmt.Sprintf("当前模型: %s", curModel))
		}
		playerRetries = 0
		continuingTools = calledTools
		if reply != "" {
			a.mu.Lock()
			a.recentSummary = append(a.recentSummary, reply)
			if len(a.recentSummary) > 6 {
				a.recentSummary = a.recentSummary[len(a.recentSummary)-6:]
			}
			a.mu.Unlock()
			a.Log("SYS", reply)
		}

		a.mu.RLock()
		hasPending := len(a.pendingInputs) > 0
		a.mu.RUnlock()
		if hasPending {
			idleBurstSteps = 0
			continue
		}
		if a.idleThrottleEnabled() && !a.hasActivePresence(tb.World) {
			idleBurstSteps++
			if calledTools && idleBurstSteps < 4 {
				// Burst-then-Rest: allow 3 consecutive tool turns with brief 3-5s pacing so mini-tasks finish cleanly.
				waitSec := 3 + rand.Intn(3)
				a.sleepOrWake(ctx, tb.World, time.Duration(waitSec)*time.Second)
			} else {
				// Rest between bursts (or after concluding reply) using config.json idle_min_sec..idle_max_sec
				// (clamped <= 180s to keep 5-min prompt cache warm).
				idleBurstSteps = 0
				a.mu.RLock()
				minS, maxS := a.cfg.IdleMinSec, a.cfg.IdleMaxSec
				a.mu.RUnlock()
				if minS < 10 {
					minS = 10
				}
				if maxS < minS {
					maxS = minS + 15
				}
				if maxS > 180 {
					maxS = 180
				}
				if minS > maxS {
					minS = maxS
				}
				waitSec := minS + rand.Intn(maxS-minS+1)
				a.sleepOrWake(ctx, tb.World, time.Duration(waitSec)*time.Second)
			}
		} else {
			idleBurstSteps = 0
			if !calledTools && interval > 0 {
				a.sleepOrWake(ctx, tb.World, time.Duration(interval)*time.Second)
			}
		}
	}
}

func (a *MooAgent) applyInvincibleBuffs() {
	a.mu.RLock()
	enabled := a.cfg.InvincibleBuffs
	a.mu.RUnlock()
	if !enabled || a.rcon == nil || a.rcon.Password == "" {
		return
	}
	user := a.cfg.Username
	_, _ = a.rcon.ExecBatch([]string{
		fmt.Sprintf("effect give %s minecraft:resistance infinite 4 true", user),
		fmt.Sprintf("effect give %s minecraft:fire_resistance infinite 0 true", user),
		fmt.Sprintf("effect give %s minecraft:regeneration infinite 1 true", user),
	})
}

func (a *MooAgent) touchWebViewer() {
	a.mu.Lock()
	a.lastWebViewAt = time.Now()
	a.mu.Unlock()
	select {
	case a.triggerCh <- struct{}{}:
	default:
	}
}

func (a *MooAgent) hasActivePresence(w *world.World) bool {
	if a.webViewers.Load() > 0 {
		return true
	}
	a.mu.RLock()
	recentWeb := !a.lastWebViewAt.IsZero() && time.Since(a.lastWebViewAt) <= 45*time.Second
	recentIM := !a.lastIMAt.IsZero() && time.Since(a.lastIMAt) <= 10*time.Minute
	a.mu.RUnlock()
	if recentWeb || recentIM {
		return true
	}
	if w == nil {
		return false
	}
	w.Mu.RLock()
	defer w.Mu.RUnlock()
	// Stay active if another player is online.
	for _, name := range w.Players {
		if name != "" && !strings.EqualFold(name, a.cfg.Username) {
			return true
		}
	}
	// Stay active during real combat or crisis (never blanket-disable throttle in Nether/End safe houses
	// or minor scratches when 20Hz/4Hz reflex layer already handles survival).
	if w.Retreating || (w.Health > 0 && w.Health <= 8) {
		return true
	}
	if !w.LastDamageAt.IsZero() && time.Since(w.LastDamageAt) <= 20*time.Second {
		return true
	}
	// Stay active when any hostile mob is within 12 blocks.
	px, py, pz := w.X, w.Y, w.Z
	for _, e := range w.Entities {
		if e.ID == w.EntityID {
			continue
		}
		if world.HostileNames[e.TypeName] || e.TypeName == "ender_dragon" {
			dx, dy, dz := e.X-px, e.Y-py, e.Z-pz
			if dx*dx+dy*dy+dz*dz <= 12*12 {
				return true
			}
		}
	}
	return false
}

// idleThrottleEnabled returns whether idle slow-down is currently active (hot-reloadable without restart).
func (a *MooAgent) idleThrottleEnabled() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cfg.IdleThrottle
}

// sleepOrWake waits up to dur, waking immediately on triggerCh (chat/IM/config toggle) or within 5s if a player joins MC.
func (a *MooAgent) sleepOrWake(ctx context.Context, w *world.World, dur time.Duration) {
	deadline := time.Now().Add(dur)
	a.mu.Lock()
	a.idleSleepingUntil = deadline
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.idleSleepingUntil = time.Time{}
		a.mu.Unlock()
	}()
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			return
		}
		step := rem
		if step > 5*time.Second {
			step = 5 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-a.triggerCh:
			return
		case <-time.After(step):
			a.reloadRuntimeConfigIfChanged()
			if !a.idleThrottleEnabled() || a.hasActivePresence(w) {
				return
			}
		}
	}
}

func (a *MooAgent) watchdogLoop(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if a.alerter == nil || !a.alerter.Enabled() {
			continue
		}
		a.mu.RLock()
		online := a.online
		paused := a.paused
		apiKey := a.cfg.APIKey
		model := a.cfg.Model
		act := a.currentAction
		lastOK := a.lastBrainOKAt
		idleUntil := a.idleSleepingUntil
		offlineSince := a.offlineSince
		w := a.world
		a.mu.RUnlock()

		now := time.Now()
		if !online && !offlineSince.IsZero() && now.Sub(offlineSince) >= 3*time.Minute {
			a.alerter.Trigger("mc_offline", "MC 服务器连接持续断开",
				fmt.Sprintf("目标服务器: %s\n已持续离线: %v\n当前状态: %s", a.cfg.MCAddr, now.Sub(offlineSince).Round(time.Second), act))
		}
		isIdleSleeping := !idleUntil.IsZero() && now.Before(idleUntil.Add(30*time.Second))
		if online && !paused && !isIdleSleeping && apiKey != "" && !lastOK.IsZero() && now.Sub(lastOK) >= 5*time.Minute {
			stateDesc := "未知"
			if w != nil {
				w.Mu.RLock()
				stateDesc = fmt.Sprintf("HP=%.0f Food=%d Pos=[%.0f,%.0f,%.0f] Dim=%s", w.Health, w.Food, w.X, w.Y, w.Z, w.Dimension)
				w.Mu.RUnlock()
			}
			a.alerter.Trigger("agent_stall", "Agent 思考停滞超过 5 分钟",
				fmt.Sprintf("已停滞时长: %v\n当前模型: %s\n卡住动作: %s\n世界状态: %s\n\n可能原因：某工具执行卡住、网络挂起或模型接口无响应。",
					now.Sub(lastOK).Round(time.Second), model, act, stateDesc))
		}
	}
}

func (a *MooAgent) pollTelemetryLoop(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(1 * time.Second):
	}
	for {
		t := a.rcon.PollTelemetry()
		a.mu.Lock()
		a.telemetry = t
		w := a.world
		a.mu.Unlock()
		if w != nil && t.DayTick != nil && *t.DayTick >= 0 {
			w.SyncDayTime(int64(*t.DayTick))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(15 * time.Second):
		}
	}
}

func (a *MooAgent) snapshot() map[string]any {
	a.mu.RLock()
	w := a.world
	online := a.online
	paused := a.paused
	action := a.currentAction
	interval := a.cfg.ThinkIntervalSec
	recent := make([]string, len(a.recentSummary))
	copy(recent, a.recentSummary)
	logs := a.logs
	if len(logs) > 80 {
		logs = logs[len(logs)-80:]
	}
	logsCopy := make([]LogEntry, len(logs))
	copy(logsCopy, logs)
	telem := a.telemetry
	a.mu.RUnlock()
	if telem.Production == nil {
		telem.Production = []rcon.ProductionItem{}
	}

	var pos any
	var gameMode any
	var yaw, pitch any
	var dim any
	hp, food := 0, 0
	timeStr := "day"
	players := []map[string]any{}
	hostiles := []map[string]any{}
	inv := map[string]int{}

	if w != nil {
		w.Mu.RLock()
		px, py, pz := w.X, w.Y, w.Z
		posReady := w.PositionReady
		if posReady {
			pos = [3]int{int(math.Round(px)), int(math.Round(py)), int(math.Round(pz))}
			yaw = int(math.Round(float64(w.Yaw)))
			pitch = int(math.Round(float64(w.Pitch)))
		}
		if w.GameMode != "" {
			gameMode = w.GameMode
		}
		if w.Dimension != "" {
			dim = w.Dimension
		}
		hp = world.DisplayHP(w.Health)
		food = int(w.Food)
		if w.DayTime >= 12500 && w.DayTime <= 23500 {
			timeStr = "night"
		}
		if posReady {
			for _, e := range w.Entities {
				if e.ID == w.EntityID {
					continue
				}
				d := math.Sqrt((e.X-px)*(e.X-px) + (e.Y-py)*(e.Y-py) + (e.Z-pz)*(e.Z-pz))
				if e.TypeName == "player" {
					name := e.PlayerName
					if name == "" {
						name = "player"
					}
					players = append(players, map[string]any{
						"name": name, "type": "player",
						"pos":  [3]int{int(math.Round(e.X)), int(math.Round(e.Y)), int(math.Round(e.Z))},
						"dist": int(math.Round(d)),
					})
				} else if world.HostileNames[e.TypeName] && d <= 24 && len(hostiles) < 12 {
					hostiles = append(hostiles, map[string]any{
						"name": e.TypeName, "type": "hostile",
						"pos":  [3]int{int(math.Round(e.X)), int(math.Round(e.Y)), int(math.Round(e.Z))},
						"dist": int(math.Round(d)),
					})
				}
			}
		}
		w.Mu.RUnlock()
		if summary := w.InvSummary(); summary != nil {
			inv = summary
		}
	}

	return map[string]any{
		"agent": map[string]any{
			"online":           online,
			"paused":           paused,
			"username":         a.cfg.Username,
			"thinkIntervalSec": interval,
			"currentAction":    action,
			"pos":              pos,
			"gameMode":         gameMode,
			"yaw":              yaw,
			"pitch":            pitch,
			"dimension":        dim,
			"hp":               hp,
			"food":             food,
			"time":             timeStr,
			"players":          players,
			"hostiles":         hostiles,
			"inv":              inv,
			"recent":           recent,
		},
		"brain":  a.brain.GetMetrics(),
		"server": telem,
		"marks":  a.marks.List(),
		"logs":   logsCopy,
	}
}

func (a *MooAgent) startAPIServer(ctx context.Context) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/config/idle-throttle", a.handleIdleThrottle)
	mux.HandleFunc("/api/admin/login", a.handleAdminLogin)
	mux.HandleFunc("/api/admin/config", a.handleAdminConfig)
	mux.HandleFunc("/api/admin/alert-test", a.handleAdminAlertTest)
	mux.HandleFunc("/api/overview", func(w http.ResponseWriter, r *http.Request) {
		setCORS(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		a.touchWebViewer()
		_ = json.NewEncoder(w).Encode(a.snapshot())
	})
	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		setCORS(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		a.touchWebViewer()
		_ = json.NewEncoder(w).Encode(a.snapshot())
	})
	mux.HandleFunc("/api/stream", func(w http.ResponseWriter, r *http.Request) {
		a.touchWebViewer()
		a.handleMJPEGStream(ctx, w, r)
	})
	mux.HandleFunc("/api/world/stream", func(w http.ResponseWriter, r *http.Request) {
		a.touchWebViewer()
		a.handleWorldStream(ctx, w, r)
	})
	mux.HandleFunc("/api/world/chunks", func(w http.ResponseWriter, r *http.Request) {
		a.touchWebViewer()
		a.handleWorldChunks(w, r)
	})
	mux.HandleFunc("/api/skin", func(w http.ResponseWriter, r *http.Request) {
		a.handlePlayerSkin(w, r)
	})
	mux.HandleFunc("/api/view", func(w http.ResponseWriter, r *http.Request) {
		setCORS(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		mode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))
		switch mode {
		case "third", "aerial", "iso", "map":
			if mode == "iso" {
				mode = "aerial"
			}
		default:
			mode = "pov"
		}
		a.mu.RLock()
		worldRef := a.world
		a.mu.RUnlock()
		if worldRef == nil {
			http.Error(w, "world not ready", http.StatusServiceUnavailable)
			return
		}

		// Single-flight 1.5s frame cache per mode: caps CPU regardless of concurrent viewer count.
		a.viewMu.Lock()
		if a.viewCache == nil {
			a.viewCache = map[string]cachedView{}
		}
		if cv, ok := a.viewCache[mode]; ok && len(cv.png) > 0 && time.Since(cv.at) < 1500*time.Millisecond {
			pngBytes := cv.png
			a.viewMu.Unlock()
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(pngBytes)
			return
		}
		var pngBytes []byte
		var err error
		switch mode {
		case "third":
			pngBytes, err = maprender.RenderThird(worldRef)
		case "aerial":
			pngBytes, err = maprender.RenderAerial(worldRef)
		case "map":
			pngBytes, err = maprender.RenderMap(worldRef)
		default:
			pngBytes, err = maprender.RenderPOV(worldRef)
		}
		if err == nil && len(pngBytes) > 0 {
			a.viewCache[mode] = cachedView{png: pngBytes, at: time.Now()}
		}
		a.viewMu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(pngBytes)
	})
	mux.HandleFunc("/api/alert/test", func(w http.ResponseWriter, r *http.Request) {
		setCORS(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if a.alerter == nil || !a.alerter.Enabled() {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "email alert not configured"})
			return
		}
		a.mu.RLock()
		model := a.cfg.Model
		act := a.currentAction
		online := a.online
		a.mu.RUnlock()
		body := fmt.Sprintf("这是一封来自 moo-agent 的测试告警邮件。\n\n在线状态: %v\n当前模型: %s\n当前动作: %s\n", online, model, act)
		if err := a.alerter.SendNow("[测试] 邮件告警连通性验证", body); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/control", func(w http.ResponseWriter, r *http.Request) {
		setCORS(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Paused           *bool `json:"paused"`
			ThinkIntervalSec *int  `json:"thinkIntervalSec"`
			MaxContextTokens *int  `json:"maxContextTokens"`
			TriggerNow       bool  `json:"triggerNow"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		a.mu.Lock()
		if body.Paused != nil {
			a.paused = *body.Paused
		}
		if body.ThinkIntervalSec != nil && *body.ThinkIntervalSec >= 0 && *body.ThinkIntervalSec <= 600 {
			a.cfg.ThinkIntervalSec = *body.ThinkIntervalSec
		}
		a.mu.Unlock()
		if body.MaxContextTokens != nil && *body.MaxContextTokens >= 16000 && *body.MaxContextTokens <= 500000 {
			a.brain.SetMaxContextTokens(*body.MaxContextTokens)
		}
		if body.TriggerNow {
			select {
			case a.triggerCh <- struct{}{}:
			default:
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		setCORS(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "not_found"})
	})

	addr := fmt.Sprintf("0.0.0.0:%d", a.cfg.APIPort)
	srv := &http.Server{Addr: addr, Handler: mux}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	a.Log("SYS", fmt.Sprintf("moo (Go) 遥测与控制 API 已监听 %s", addr))
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		a.Log("ERR", "API 服务异常: "+err.Error())
	}
}

func setCORS(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET,POST,OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
}
