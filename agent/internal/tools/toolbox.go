package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	pk "github.com/Tnze/go-mc/net/packet"
	"github.com/minorcell/moo-mc/agent/internal/motion"
	"github.com/minorcell/moo-mc/agent/internal/proto"
	"github.com/minorcell/moo-mc/agent/internal/rcon"
	"github.com/minorcell/moo-mc/agent/internal/spatial"
	"github.com/minorcell/moo-mc/agent/internal/world"
)

var reNonIdent = regexp.MustCompile(`[^a-zA-Z0-9_]`)

type ToolDef struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type Toolbox struct {
	Client    *proto.Client
	World     *world.World
	Ctrl      *motion.Controller
	Spatial   *spatial.Engine
	RCON      *rcon.Client
	Marks     *MarkStore
	Todos     *TodoStore
	Timers    *TimerStore
	Contacts  *ContactStore
	IMBackend IMBackend
	Username       string
	OnAction       func(label string)
	ActionMu       sync.Mutex
	activeCancelMu sync.Mutex
	activeCancel   context.CancelFunc
	activeToolName string
	reflexMu       sync.Mutex
	reflexEvents   []string
	droppedMu      sync.Mutex
	recentDropped  map[string]time.Time
	failedBlkMu        sync.Mutex
	failedBlocks       map[[3]int]failedBlockEntry
	chatMu             sync.Mutex
	lastChatAt         time.Time
	lastChatNorm       string
	lastIncomingChatAt time.Time
	chatNow            func() time.Time
	chatSendFn         func(msg string) error
}

type failedBlockEntry struct {
	count int
	until time.Time
}

// MarkBlockFailed records a failed dig attempt at pos; after 2 failures the coordinate
// is skipped by auto-mining for 3 minutes (Mindcraft collect_failed TTL).
func (tb *Toolbox) MarkBlockFailed(x, y, z int) {
	tb.failedBlkMu.Lock()
	defer tb.failedBlkMu.Unlock()
	if tb.failedBlocks == nil {
		tb.failedBlocks = make(map[[3]int]failedBlockEntry)
	}
	k := [3]int{x, y, z}
	now := time.Now()
	cur := tb.failedBlocks[k]
	if now.After(cur.until) {
		cur.count = 0
	}
	cur.count++
	cur.until = now.Add(3 * time.Minute)
	tb.failedBlocks[k] = cur
}

// IsBlockFailed reports whether pos is currently blacklisted (>=2 failures within 3 minutes).
func (tb *Toolbox) IsBlockFailed(x, y, z int) bool {
	tb.failedBlkMu.Lock()
	defer tb.failedBlkMu.Unlock()
	if tb.failedBlocks == nil {
		return false
	}
	k := [3]int{x, y, z}
	cur, ok := tb.failedBlocks[k]
	if !ok {
		return false
	}
	if time.Now().After(cur.until) {
		delete(tb.failedBlocks, k)
		return false
	}
	return cur.count >= 2
}

// ReflexEat eats food directly without re-locking ActionMu (used during temporary Goto pause).
func (tb *Toolbox) ReflexEat(ctx context.Context) bool {
	res := tb.useEat(ctx, map[string]any{})
	ok, _ := res["ok"].(bool)
	alreadyFull, _ := res["alreadyFull"].(bool)
	return ok && !alreadyFull
}

// EquipOffhandForReflex swaps a named item (e.g. totem_of_undying) into offhand without re-locking ActionMu.
func (tb *Toolbox) EquipOffhandForReflex(itemName string) bool {
	res := tb.useEquipSingle(map[string]any{"item": itemName, "slot": "off-hand"})
	ok, _ := res["ok"].(bool)
	return ok
}

// DrinkForReflex drinks a specific item (e.g. milk_bucket / honey_bottle) without re-locking ActionMu.
func (tb *Toolbox) DrinkForReflex(ctx context.Context, itemName string) bool {
	slot := tb.ensureInHotbar(func(n string) bool { return n == itemName })
	if slot < 0 {
		return false
	}
	tb.selectHotbar(slot)
	dur := drinkDuration(itemName)
	if dur <= 0 {
		return false
	}
	res := tb.drinkHeldItem(ctx, itemName, dur)
	ok, _ := res["ok"].(bool)
	return ok
}

// EnsureHotbarInvariants keeps at least 1 disposable scaffold stack in the hotbar when available
// in slots 9..35 (stationary-safe, Baritone InventoryBehavior invariant).
func (tb *Toolbox) EnsureHotbarInvariants() {
	if tb.World == nil {
		return
	}
	tb.World.Mu.RLock()
	hasHotbarScaf := false
	for i := 0; i < 9; i++ {
		if tb.World.Inv[36+i].Count > 0 && isDisposableScaffold(tb.World.Inv[36+i].Name) {
			hasHotbarScaf = true
			break
		}
	}
	tb.World.Mu.RUnlock()
	if hasHotbarScaf {
		return
	}
	if item := tb.findScaffoldItem(); item != "" {
		_ = tb.ensureInHotbar(func(n string) bool { return n == item })
	}
}

// ActiveToolName returns the name of the currently executing tool (or "" if idle).
func (tb *Toolbox) ActiveToolName() string {
	tb.activeCancelMu.Lock()
	defer tb.activeCancelMu.Unlock()
	return tb.activeToolName
}

// CancelActiveTool preempts any currently executing tool (used by survival reflex on lethal hazard).
func (tb *Toolbox) CancelActiveTool() bool {
	tb.activeCancelMu.Lock()
	fn := tb.activeCancel
	tb.activeCancelMu.Unlock()
	if fn != nil {
		fn()
		return true
	}
	return false
}

// RecordReflexEvent appends a short survival reflex event to be surfaced in the next Heartbeat.
func (tb *Toolbox) RecordReflexEvent(msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	tb.reflexMu.Lock()
	tb.reflexEvents = append(tb.reflexEvents, msg)
	if len(tb.reflexEvents) > 6 {
		tb.reflexEvents = tb.reflexEvents[len(tb.reflexEvents)-6:]
	}
	tb.reflexMu.Unlock()
}

func (tb *Toolbox) drainReflexEvents() []string {
	tb.reflexMu.Lock()
	defer tb.reflexMu.Unlock()
	if len(tb.reflexEvents) == 0 {
		return nil
	}
	out := tb.reflexEvents
	tb.reflexEvents = nil
	return out
}

func (tb *Toolbox) markDropped(itemName string) {
	if itemName == "" {
		return
	}
	tb.droppedMu.Lock()
	if tb.recentDropped == nil {
		tb.recentDropped = map[string]time.Time{}
	}
	tb.recentDropped[itemName] = time.Now()
	tb.droppedMu.Unlock()
}

func (tb *Toolbox) isRecentlyDropped(itemName string) bool {
	if itemName == "" {
		return false
	}
	tb.droppedMu.Lock()
	defer tb.droppedMu.Unlock()
	t, ok := tb.recentDropped[itemName]
	if !ok {
		return false
	}
	if time.Since(t) > 30*time.Second {
		delete(tb.recentDropped, itemName)
		return false
	}
	return true
}

func Definitions() []ToolDef {
	desc := map[string]any{"type": "string", "description": "用第一人称说一句你正在做什么，20字以内，不写坐标和工具名。"}
	return []ToolDef{
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "observe",
				Description: "三维空间查询引擎（只读、0ms 本地体素计算）。支持五种正交模式：scan=周围空间区域拓扑/通道/实体/背包；read=无损3D盒分解或高度场/单格详情；match=按几何与物理条件检索位置；relate=两点距离/触及/3D视线/A*可达性与途经通道；diff=时间快照或两片空间对比。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"description": desc,
						"mode":        map[string]any{"type": "string", "enum": []string{"scan", "read", "match", "relate", "diff"}, "description": "查询模式，不传默认 scan"},
						"radius":      map[string]any{"type": "number", "description": "scan(默认24,最大48) 或 match(默认20,最大32) 搜索半径"},
						"center":      map[string]any{"type": "array", "items": map[string]any{"type": "number"}, "description": "scan 可选中心 [x,y,z]，默认自身"},
						"pos":         map[string]any{"type": "array", "items": map[string]any{"type": "number"}, "description": "read 单格坐标 [x,y,z]"},
						"box":         map[string]any{"type": "array", "items": map[string]any{"type": "number"}, "description": "read/match/diff 立方体范围 [x1,y1,z1,x2,y2,z2]"},
						"ref":         map[string]any{"type": "string", "description": "read/match 对象引用（self / region:x,y,z / entity:<id>）"},
						"repr":        map[string]any{"type": "string", "enum": []string{"boxes", "heightfield", "voxels", "slice"}, "description": "read 输出表示，默认 boxes（无损3D盒压缩）；slice 为按 Y 层展开的 2D 字符平面切片，适合一眼核对围栏/墙体缺口与建筑对齐"},
						"include_air": map[string]any{"type": "boolean", "description": "read 是否包含空气盒，默认 false"},
						"footprint":   map[string]any{"type": "array", "items": map[string]any{"type": "number"}, "description": "match 所需尺寸 [dx,dy,dz]，默认 [1,2,1]"},
						"floor":       map[string]any{"type": "string", "description": "match 地面条件（solid/liquid/any 或方块名）"},
						"volume":      map[string]any{"type": "string", "description": "match 空间体积条件（air/passable/liquid/hazard/any 或方块名）"},
						"sky":         map[string]any{"type": "boolean", "description": "match 露天条件（true=露天, false=有顶遮蔽）"},
						"reachable":   map[string]any{"type": "boolean", "description": "match 是否仅返回从当前位置可步行到达的候选"},
						"near":        map[string]any{"type": "string", "description": "match 要求附近4格内存在该方块/谓词"},
						"not_near":    map[string]any{"type": "string", "description": "match 要求附近4格内不存在该方块/谓词"},
						"limit":       map[string]any{"type": "integer", "description": "match 返回上限，默认 8"},
						"from":        map[string]any{"description": "relate 起点（默认 self，可传 [x,y,z] 或 ref）"},
						"to":          map[string]any{"description": "relate 终点（[x,y,z] / region:x,y,z / entity:<id>）"},
						"action":      map[string]any{"type": "string", "enum": []string{"snapshot"}, "description": "diff 保存时间快照时传 snapshot"},
						"since":       map[string]any{"type": "string", "description": "diff 对比指定 snapshot_id 至今的变化"},
						"box_a":       map[string]any{"type": "array", "items": map[string]any{"type": "number"}, "description": "diff 空间对比区域 A [x1,y1,z1,x2,y2,z2]"},
						"box_b":       map[string]any{"type": "array", "items": map[string]any{"type": "number"}, "description": "diff 空间对比区域 B [x1,y1,z1,x2,y2,z2]"},
						"mirror":      map[string]any{"type": "string", "enum": []string{"x", "z"}, "description": "diff 空间对比可选镜像轴"},
					},
					"required": []string{"description"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "go",
				Description: "移动或探索。point=3D A*寻路到(x,y,z)（只传x,z可自动水平抵达）；target=走向玩家/生物；explore=向未访问过的区块前沿探索；search=沿方向连续探索直到发现指定 target_block 或 target_entity；wander=附近漫步；turn=转身。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"description":   desc,
						"mode":          map[string]any{"type": "string", "enum": []string{"point", "target", "explore", "search", "wander", "turn"}},
						"x":             map[string]any{"type": "number"},
						"y":             map[string]any{"type": "number"},
						"z":             map[string]any{"type": "number"},
						"target":        map[string]any{"type": "string"},
						"mark":          map[string]any{"type": "string"},
						"radius":        map[string]any{"type": "number"},
						"degrees":       map[string]any{"type": "number"},
						"direction":     map[string]any{"type": "string", "description": "search 方向：n/s/e/w/ne/nw/se/sw（可选）"},
						"target_block":  map[string]any{"type": "string", "description": "search 目标方块关键词（如 iron_ore / oak_log）"},
						"target_entity": map[string]any{"type": "string", "description": "search 目标生物关键词（如 sheep / villager）"},
						"max_steps":     map[string]any{"type": "number", "description": "search 最大探索步数（默认 4，最多 8）"},
					},
					"required": []string{"description", "mode"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "dig",
				Description: "破坏或采集方块（自动切最佳工具）。传具体坐标(x,y,z)或关键词 block + count 批量采集。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"description": desc,
						"x":           map[string]any{"type": "number"},
						"y":           map[string]any{"type": "number"},
						"z":           map[string]any{"type": "number"},
						"positions":   map[string]any{"type": "array", "items": map[string]any{"type": "array", "items": map[string]any{"type": "number"}}, "description": "可选：批量挖掘指定坐标序列 [[x,y,z], ...]（最多 16 格）"},
						"block":       map[string]any{"type": "string", "description": "方块名关键词，如 oak_log / iron_ore / stone"},
						"count":       map[string]any{"type": "number", "description": "采集数量 1~12"},
					},
					"required": []string{"description"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "place",
				Description: "放置背包里的方块或物品（自动从背包调到快捷栏；对当前脚下坐标放置实体方块会自动跳起垫脚）。支持单坐标 (x,y,z) 或批量 positions 序列。定向或多格方块（床、门、楼梯、箱子、熔炉、活塞等）可传 facing 指定水平朝向；半砖/倒置楼梯/活板门可传 half。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"description": desc,
						"item":        map[string]any{"type": "string"},
						"x":           map[string]any{"type": "number"},
						"y":           map[string]any{"type": "number"},
						"z":           map[string]any{"type": "number"},
						"positions":   map[string]any{"type": "array", "items": map[string]any{"type": "array", "items": map[string]any{"type": "number"}}, "description": "可选：同材质批量放置坐标序列 [[x,y,z], ...]（最多 16 格）"},
						"facing":      map[string]any{"type": "string", "enum": []string{"north", "south", "east", "west"}, "description": "可选：放置时的水平朝向（north=-Z, south=+Z, east=+X, west=-X），用于控制床/门/楼梯/箱子/熔炉等定向方块朝向"},
						"half":        map[string]any{"type": "string", "enum": []string{"bottom", "top"}, "description": "可选：放置于方块下半格(bottom)或上半格(top)，用于半砖/倒置楼梯/活板门"},
					},
					"required": []string{"description", "item"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "use",
				Description: "全能交互：eat、attack、sleep、chest(inspect/take/put，支持 items 批量存取)、craft、smelt(inspect/put/take)、trade(list/buy)、enchant(附魔台 inspect/apply)、anvil(铁砧合成/修复/重命名)、smith(锻造台升级)、brew(酿造台 inspect/put/take)、grind(砂轮拆附魔/修复)、stonecut(切石机)、interact(投末影之眼/喝药水/抛喷溅药水/瞄准珍珠/钓鱼/打水/喂动物/开关)、equip(支持 items)、drop(支持 items)、dismount。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"description": desc,
						"action":      map[string]any{"type": "string", "enum": []string{"eat", "attack", "sleep", "chest", "craft", "smelt", "trade", "enchant", "anvil", "smith", "brew", "grind", "stonecut", "interact", "equip", "drop", "dismount"}},
						"op":          map[string]any{"type": "string", "description": "inspect / take / put / list / buy / apply"},
						"chest_op":    map[string]any{"type": "string", "enum": []string{"inspect", "take", "put"}},
						"target":      map[string]any{"type": "string"},
						"block":       map[string]any{"type": "string"},
						"second_item": map[string]any{"type": "string", "description": "可选副物品（铁砧副槽/锻造材料/酿造瓶子）"},
						"template":    map[string]any{"type": "string", "description": "可选锻造模板名（默认 smithing_template）"},
						"rename":      map[string]any{"type": "string", "description": "可选铁砧重命名"},
						"option":      map[string]any{"type": "number", "description": "附魔台档位 1/2/3 或切石机配方索引"},
						"item":        map[string]any{"type": "string"},
						"items": map[string]any{
							"type":        "array",
							"description": "可选批量物品列表（适用于 chest put/take、smelt put、drop、equip），元素可为物品名字符串或 {item, count?, slot?}",
							"items":       map[string]any{"type": "object"},
						},
						"slot":        map[string]any{"type": "string", "enum": []string{"hand", "off-hand", "head", "torso", "legs", "feet", "input", "fuel"}},
						"trade_index": map[string]any{"type": "number"},
						"count":       map[string]any{"type": "number"},
						"x":           map[string]any{"type": "number"},
						"y":           map[string]any{"type": "number"},
						"z":           map[string]any{"type": "number"},
					},
					"required": []string{"description", "action"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "mark",
				Description: fmt.Sprintf("保存、查看或删除自己命名的地点书签（最多%d个）。", MarkLimit),
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"description": desc,
						"action":      map[string]any{"type": "string", "enum": []string{"save", "list", "delete"}},
						"name":        map[string]any{"type": "string"},
						"note":        map[string]any{"type": "string"},
					},
					"required": []string{"description", "action"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "todo",
				Description: fmt.Sprintf("管理多步任务的待办清单（全量覆盖，最多%d条）。3步以上的复杂目标用于拆解与追踪进度；同时最多仅1项为 in_progress；传空数组 [] 清空；不传 items 查看当前清单。", TodoLimit),
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"description": desc,
						"items": map[string]any{
							"type":        "array",
							"description": "完整待办列表（全量覆盖）；传 [] 清空，省略则查看当前清单",
							"items": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"text":   map[string]any{"type": "string", "description": "简明具体的步骤描述"},
									"status": map[string]any{"type": "string", "enum": []string{"pending", "in_progress", "completed", "blocked"}},
								},
								"required": []string{"text", "status"},
							},
						},
					},
					"required": []string{"description"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "build",
				Description: "声明式分层建造/清障工具（最多 128 格）。按从下到上逐层自动清障、补料、放置并重试，适合高效搭墙、地板、屋顶、空心屋或清理区域。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"description": desc,
						"shape":       map[string]any{"type": "string", "enum": []string{"solid", "hollow", "walls", "clear", "blocks"}},
						"item":        map[string]any{"type": "string", "description": "建筑方块名（shape=clear 时可省略）"},
						"from":        map[string]any{"type": "array", "items": map[string]any{"type": "number"}, "description": "起始角坐标 [x1,y1,z1]"},
						"to":          map[string]any{"type": "array", "items": map[string]any{"type": "number"}, "description": "对角坐标 [x2,y2,z2]"},
						"blocks":      map[string]any{"type": "array", "items": map[string]any{"type": "array", "items": map[string]any{"type": "number"}}, "description": "shape=blocks 时的坐标列表 [[x,y,z], ...]"},
					},
					"required": []string{"description", "shape"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "timer",
				Description: "设置非阻塞定时提醒（最多同时 3 个，5~600 秒）。适合烧矿、农作物生长等等待期间去做别的事，到点自动唤醒提醒。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"description": desc,
						"action":      map[string]any{"type": "string", "enum": []string{"set", "list", "cancel"}},
						"label":       map[string]any{"type": "string", "description": "提醒标签（如 收熔炉铁锭）"},
						"seconds":     map[string]any{"type": "number", "description": "延迟秒数（5~600）"},
					},
					"required": []string{"description"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "cmd",
				Description: "管理员命令工具（平时尽量不使用，建造/采集/耕种/战斗均应靠原版生存操作完成；仅在长距离传送、紧急危险脱困或玩家明确要求时使用；tp 务必写玩家名 moo 而非 @p/@s，且选有实心方块的地面坐标）：支持单条 command 或批量 commands（一次最多 20 条，单次 RCON 批量顺序执行）。可执行几乎所有 Minecraft 命令（仅服管开关服/白名单/OP 不可用）。对 fill 可先设 dry_run=true 零破坏预览影响的方块和矿石/箱子告警。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"description": desc,
						"command":     map[string]any{"type": "string", "description": "单条 Minecraft 命令"},
						"commands":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "批量 Minecraft 命令列表（一次最多 20 条）"},
						"dry_run":     map[string]any{"type": "boolean", "description": "仅对 fill 生效：设为 true 时不真执行，先只读预览将覆盖哪些方块"},
						"reason":      map[string]any{"type": "string", "description": "简短说明用途"},
					},
					"required": []string{"description"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "chat",
				Description: "在 Minecraft 游戏公屏发言（仅游戏内在线玩家可见）。内置发言冷却（无其他玩家新消息时冷却更长，且禁止短时间复读），无新进展或对方未回复时请勿反复发言。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"description": desc,
						"message":     map[string]any{"type": "string"},
					},
					"required": []string{"description", "message"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "im",
				Description: "世界外通信工具（Discord / IM）：与不在游戏内或通过外部 IM 联系你的玩家交流。支持 action=send(发消息/附带 4 种高清实时渲染截图)、contacts(查看联系人列表)、bind(将外部 user_id 绑定到玩家名)。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"description": desc,
						"action":      map[string]any{"type": "string", "enum": []string{"send", "contacts", "bind"}, "description": "默认 send"},
						"to":          map[string]any{"type": "string", "description": "目标联系人名或 chat_id，省略则发给最近联系的会话"},
						"message":     map[string]any{"type": "string", "description": "要发送的 Markdown 消息内容"},
						"image_mode":  map[string]any{"type": "string", "enum": []string{"pov", "third", "aerial", "map", "iso"}, "description": "可选：附带实时渲染图片——pov=第一人称广角 3D 截图(1280x720)，third=F5 第三人称过肩视角(可见 Moo 自身)，aerial=真 3D 高空斜视角建筑航拍(iso 为兼容别名)，map=128×128 区块高清俯视地形地图"},
						"attach_map":  map[string]any{"type": "boolean", "description": "可选：兼容开关，true 默认附带 aerial 高空 3D 航拍图"},
						"user_id":     map[string]any{"type": "string", "description": "bind 时指定的外部 user_id（省略则绑定最近发消息的用户）"},
						"name":        map[string]any{"type": "string", "description": "bind 时绑定的玩家名或称呼"},
						"note":        map[string]any{"type": "string", "description": "bind 时的备注"},
					},
					"required": []string{"description"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "wiki",
				Description: "查询官方英文 Minecraft Wiki（minecraft.wiki）与本地合成配方：适合查物品机制、红石特性、矿石分布、生物行为或命令语法。统一用英文词条名（如 hopper、copper_ore、redstone_repeater、Commands/fill）。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"description": desc,
						"query":       map[string]any{"type": "string", "description": "英文词条或物品/方块 ID（如 hopper / copper_ore / Commands/fill）"},
						"section":     map[string]any{"type": "string", "description": "可选：只截取指定章节，如 Obtaining / Usage / Crafting / Syntax"},
						"page":        map[string]any{"type": "integer", "description": "可选：分页页码（从 1 开始，默认 1；当 hasMore=true 时可翻下一页）"},
					},
					"required": []string{"description", "query"},
				},
			},
		},
	}
}

func (tb *Toolbox) Heartbeat() map[string]any {
	tb.World.Mu.RLock()
	px, py, pz := tb.World.X, tb.World.Y, tb.World.Z
	x, y, z := int(math.Floor(px)), int(math.Floor(py)), int(math.Floor(pz))
	hp, food := world.DisplayHP(tb.World.Health), tb.World.Food
	gm := tb.World.GameMode
	dim := strings.TrimPrefix(tb.World.Dimension, "minecraft:")
	if dim == "" {
		dim = "overworld"
	}
	dt := tb.World.DayTime
	held := tb.World.Inv[36+tb.World.HeldSlot].Name
	offhand := tb.World.Inv[45].Name
	expLvl := tb.World.ExpLevel
	air := tb.World.Air
	onFire := tb.World.OnFire
	sleeping := tb.World.Sleeping
	ridingName := ""
	if tb.World.RidingID != 0 {
		if re, ok := tb.World.Entities[tb.World.RidingID]; ok && re != nil {
			ridingName = re.TypeName
		}
	}
	var effects []string
	for effID, lvl := range tb.World.Effects {
		if lvl > 0 {
			if nm := world.EffectNameByID(effID); nm != "" {
				effects = append(effects, fmt.Sprintf("%s %d", nm, lvl))
			}
		}
	}
	sort.Strings(effects)
	armorCount := 0
	for _, slotIdx := range []int{5, 6, 7, 8} {
		if tb.World.Inv[slotIdx].Count > 0 && tb.World.Inv[slotIdx].Name != "" {
			armorCount++
		}
	}
	usedSlots := 0
	for i := 9; i <= 44; i++ {
		if tb.World.Inv[i].Count > 0 && tb.World.Inv[i].Name != "" {
			usedSlots++
		}
	}

	var players []string
	var hostiles []string
	for _, e := range tb.World.Entities {
		if e.ID == tb.World.EntityID {
			continue
		}
		d := math.Sqrt((e.X-px)*(e.X-px) + (e.Y-py)*(e.Y-py) + (e.Z-pz)*(e.Z-pz))
		if e.TypeName == "player" {
			name := e.PlayerName
			if name == "" {
				name = "player"
			}
			if e.Sleeping {
				players = append(players, fmt.Sprintf("%s(%dm,sleeping)", name, int(math.Round(d))))
			} else {
				players = append(players, fmt.Sprintf("%s(%dm)", name, int(math.Round(d))))
			}
		} else if world.HostileNames[e.TypeName] && d <= 16 && math.Abs(e.Y-py) <= 3.5 && len(hostiles) < 3 {
			hostiles = append(hostiles, fmt.Sprintf("%s(%dm)", e.TypeName, int(math.Round(d))))
		}
	}
	tb.World.Mu.RUnlock()

	clock, _ := formatWorldClock(dt)
	out := map[string]any{
		"pos":       [3]int{x, y, z},
		"dimension": dim,
		"gameMode":  gm,
		"hp":        hp,
		"food":      food,
		"held":      held,
		"time":      clock,
	}
	if usedSlots >= 36 {
		out["invFull"] = true
	} else if usedSlots >= 30 {
		out["invUsed"] = fmt.Sprintf("%d/36", usedSlots)
	}
	if w := tb.World.Weather(); w != "clear" {
		out["weather"] = w
	}
	if tb.World.UnderRoof() {
		out["underRoof"] = true
	}
	if offhand != "" {
		out["offhand"] = offhand
	}
	if armorCount > 0 {
		out["armorPieces"] = armorCount
	}
	if expLvl > 0 {
		out["expLvl"] = expLvl
	}
	if air < 240 {
		bubbles := (air + 29) / 30
		if bubbles < 0 {
			bubbles = 0
		}
		out["air"] = fmt.Sprintf("%d/10", bubbles)
	}
	if onFire {
		out["onFire"] = true
	}
	if sleeping {
		out["sleeping"] = true
	}
	if ridingName != "" {
		out["riding"] = ridingName
	}
	if len(effects) > 0 {
		out["effects"] = effects
	}
	if len(players) > 0 {
		out["players"] = players
	}
	if len(hostiles) > 0 {
		out["hostiles"] = hostiles
	}
	if evs := tb.drainReflexEvents(); len(evs) > 0 {
		out["reflex"] = evs
	}
	return out
}

func (tb *Toolbox) Execute(ctx context.Context, name string, rawArgs string) string {
	return tb.ExecuteWithOptions(ctx, name, rawArgs, false)
}

func (tb *Toolbox) ExecuteWithOptions(ctx context.Context, name string, rawArgs string, omitAround bool) string {
	tb.ActionMu.Lock()
	defer tb.ActionMu.Unlock()

	toolCtx, cancelTool := context.WithCancel(ctx)
	tb.activeCancelMu.Lock()
	tb.activeCancel = cancelTool
	tb.activeToolName = name
	tb.activeCancelMu.Unlock()
	defer func() {
		tb.activeCancelMu.Lock()
		tb.activeCancel = nil
		tb.activeToolName = ""
		tb.activeCancelMu.Unlock()
		cancelTool()
	}()
	ctx = toolCtx

	var args map[string]any
	if strings.TrimSpace(rawArgs) != "" {
		if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
			b, _ := json.Marshal(map[string]any{"ok": false, "reason": "bad_args", "hint": "请提供合法 JSON 参数"})
			return string(b)
		}
	}
	if args == nil {
		args = map[string]any{}
	}
	if desc, _ := args["description"].(string); desc != "" && tb.OnAction != nil {
		tb.OnAction(truncateRunes(desc, 36))
	}

	var beforeInv map[string]int
	trackInv := tb.World != nil && (name == "go" || name == "dig" || name == "place" || name == "build" || name == "use" || name == "cmd")
	if trackInv {
		beforeInv = tb.World.InvSummary()
	}
	var beforeHP float32
	var beforeDmgSeq, beforeDeathSeq uint64
	var beforePos [3]int
	var beforeOverlayAt time.Time
	if tb.World != nil {
		tb.World.Mu.RLock()
		beforeHP = tb.World.Health
		beforeDmgSeq = tb.World.DamageSeq
		beforeDeathSeq = tb.World.DeathSeq
		beforeOverlayAt = tb.World.LastOverlayAt
		beforePos = [3]int{int(math.Floor(tb.World.X)), int(math.Floor(tb.World.Y)), int(math.Floor(tb.World.Z))}
		tb.World.Mu.RUnlock()
	}

	var res any
	switch name {
	case "observe":
		res = tb.ObserveDispatch(args)
	case "go":
		res = tb.Go(ctx, args)
	case "dig":
		res = tb.Dig(ctx, args)
	case "place":
		res = tb.Place(ctx, args)
	case "use":
		res = tb.Use(ctx, args)
	case "mark":
		res = tb.Mark(args)
	case "todo":
		res = tb.Todo(args)
	case "build":
		res = tb.Build(ctx, args)
	case "timer":
		res = tb.Timer(args)
	case "cmd":
		res = tb.RunAdminCmd(args)
	case "chat":
		res = tb.Chat(args)
	case "im":
		res = tb.IM(args)
	case "wiki":
		res = tb.Wiki(ctx, args)
	default:
		res = map[string]any{"ok": false, "reason": "unknown_tool:" + name}
	}

	if resMap, ok := res.(map[string]any); ok && resMap != nil {
		if trackInv {
			if _, hasGained := resMap["gained"]; !hasGained {
				if delta := diffInvSummary(beforeInv, tb.World.InvSummary()); len(delta) > 0 {
					resMap["invDelta"] = delta
				}
			}
		}
		if tb.World != nil {
			// On no_item, no_food, or invFull, include current inventory summary so the LLM never guesses blindly.
			reasonStr, _ := resMap["reason"].(string)
			invFull, _ := resMap["invFull"].(bool)
			if (reasonStr == "no_item" || reasonStr == "no_food" || invFull) && resMap["inv"] == nil {
				resMap["inv"] = tb.World.InvSummary()
			}

			// Attach combat/damage alert whenever HP dropped or death occurred during tool execution.
			tb.World.Mu.RLock()
			afterHP := tb.World.Health
			damaged := tb.World.DamageSeq > beforeDmgSeq || afterHP < beforeHP
			died := tb.World.DeathSeq > beforeDeathSeq
			tb.World.Mu.RUnlock()
			if damaged || died {
				resMap["alert"] = tb.buildCombatAlert(beforeHP, afterHP, died)
			}

			// Physics-driven spatial surroundings: whenever the agent modified local blocks (dig/place/interact),
			// wait briefly for any induced vertical fall/jump to settle on the ground before snapshotting env.pos & around.
			worldEdited := name == "dig" || name == "place" || name == "build" || (name == "use" && strings.EqualFold(strArg(args, "action"), "interact"))
			if worldEdited {
				tb.settleVerticalPhysics(ctx, beforeDmgSeq, beforeDeathSeq, 600*time.Millisecond)
			}

			// Attach lightweight ambient environment state (live pos, day/night countdown, vitals, weather)
			// on all action/command tools AND on ANY tool if the agent's block position changed during execution
			// (e.g. knockback, water current, fall, or external teleport while calling observe/im/wiki/chat).
			px, py, pz := tb.World.Pos()
			afterPos := [3]int{int(math.Floor(px)), int(math.Floor(py)), int(math.Floor(pz))}
			posChanged := afterPos != beforePos
			isActionTool := name == "go" || name == "dig" || name == "place" || name == "build" || name == "use" || name == "cmd"
			if (isActionTool || posChanged) && resMap["env"] == nil {
				resMap["env"] = tb.ambientEnv()
			}
			// Universally attach any new server actionbar/overlay message received during tool execution.
			tb.World.Mu.RLock()
			newOverlay := ""
			if tb.World.LastOverlayAt.After(beforeOverlayAt) && tb.World.LastOverlayMsg != "" {
				newOverlay = tb.World.LastOverlayMsg
			}
			tb.World.Mu.RUnlock()
			if newOverlay != "" && resMap["serverMsg"] == nil {
				if envMap, ok := resMap["env"].(map[string]any); ok {
					envMap["overlay"] = newOverlay
				} else {
					resMap["overlay"] = newOverlay
				}
			}

			if (posChanged || worldEdited) && (!omitAround || resMap["ok"] == false) {
				hasAround := resMap["around"] != nil || resMap["near"] != nil
				if !hasAround {
					if selfMap, ok := resMap["self"].(map[string]any); ok && selfMap["around"] != nil {
						hasAround = true
					}
				}
				if !hasAround {
					resMap["around"] = tb.localAround(afterPos)
				}
			}
		}
	}

	b, _ := json.Marshal(res)
	return string(b)
}

// settleVerticalPhysics waits briefly after terrain-modifying actions (e.g. breaking the block
// under one's feet or pillar-jumping) until gravity settles OnGround so post-action env.pos and
// around reflect the true landed state rather than a mid-air snapshot.
func (tb *Toolbox) settleVerticalPhysics(ctx context.Context, beforeDmgSeq, beforeDeathSeq uint64, maxWait time.Duration) {
	if tb.World == nil || tb.Ctrl == nil || maxWait <= 0 {
		return
	}
	deadline := time.Now().Add(maxWait)
	for {
		tb.World.Mu.RLock()
		ready := tb.World.PositionReady
		onGround := tb.World.OnGround
		dmgOrDeath := tb.World.DamageSeq > beforeDmgSeq || tb.World.DeathSeq > beforeDeathSeq
		px, py, pz := tb.World.X, tb.World.Y, tb.World.Z
		tb.World.Mu.RUnlock()
		if !ready || onGround || dmgOrDeath || ctx.Err() != nil || !time.Now().Before(deadline) {
			return
		}
		feetBlk := tb.World.GetBlockName(int(math.Floor(px)), int(math.Floor(py)), int(math.Floor(pz)))
		if world.IsLiquid(feetBlk) || world.IsClimbable(feetBlk) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func (tb *Toolbox) ambientEnv() map[string]any {
	tb.World.Mu.RLock()
	wx, wy, wz := tb.World.X, tb.World.Y, tb.World.Z
	px, py, pz := int(math.Floor(wx)), int(math.Floor(wy)), int(math.Floor(wz))
	eyeY := int(math.Floor(wy + 1.62))
	dt := tb.World.DayTime
	hp := world.DisplayHP(tb.World.Health)
	food := tb.World.Food
	air := tb.World.Air
	onFire := tb.World.OnFire
	sleeping := tb.World.Sleeping
	rain := tb.World.RainLevel
	thunder := tb.World.ThunderLvl
	dim := strings.TrimPrefix(strings.TrimSpace(tb.World.Dimension), "minecraft:")
	ridingName := ""
	if tb.World.RidingID != 0 {
		if re, ok := tb.World.Entities[tb.World.RidingID]; ok && re != nil {
			ridingName = re.TypeName
		}
	}
	var effects []string
	for effID, lvl := range tb.World.Effects {
		if lvl > 0 {
			if nm := world.EffectNameByID(effID); nm != "" {
				effects = append(effects, fmt.Sprintf("%s %d", nm, lvl))
			}
		}
	}
	sort.Strings(effects)
	var lowDur []string
	checkSlots := []int{36 + tb.World.HeldSlot, 45, 5, 6, 7, 8}
	for _, idx := range checkSlots {
		if idx < 0 || idx >= len(tb.World.Inv) {
			continue
		}
		s := tb.World.Inv[idx]
		if s.Count <= 0 || s.Name == "" || s.Damage <= 0 {
			continue
		}
		if mx := world.ItemMaxDamage(s.Name); mx > 0 {
			rem := mx - s.Damage
			if rem < 0 {
				rem = 0
			}
			if rem*100 <= mx*15 {
				lowDur = append(lowDur, fmt.Sprintf("%s(%d/%d)", s.Name, rem, mx))
			}
		}
	}
	usedSlots := 0
	for i := 9; i <= 44; i++ {
		if tb.World.Inv[i].Count > 0 && tb.World.Inv[i].Name != "" {
			usedSlots++
		}
	}
	tb.World.Mu.RUnlock()

	feetBlk := tb.World.GetBlockName(px, py, pz)
	eyeBlk := tb.World.GetBlockName(px, eyeY, pz)
	inLava := feetBlk == "lava" || eyeBlk == "lava"
	inWater := !inLava && (feetBlk == "water" || feetBlk == "bubble_column" || eyeBlk == "water" || eyeBlk == "bubble_column")

	clock, _ := formatWorldClock(dt)
	env := map[string]any{
		"pos":  [3]int{px, py, pz},
		"time": clock,
		"hp":   hp,
		"food": food,
	}
	if air < 240 {
		bubbles := (air + 29) / 30
		if bubbles < 0 {
			bubbles = 0
		}
		if air <= 0 {
			env["air"] = "0/10(溺水中)"
		} else {
			env["air"] = fmt.Sprintf("%d/10", bubbles)
		}
	}
	if onFire {
		env["onFire"] = true
	}
	if inLava {
		env["inLava"] = true
	} else if inWater {
		env["inWater"] = true
	}
	if sleeping {
		env["sleeping"] = true
	}
	if ridingName != "" {
		env["riding"] = ridingName
	}
	if len(effects) > 0 {
		env["effects"] = effects
	}
	if len(lowDur) > 0 {
		env["lowDur"] = lowDur
	}
	if thunder > 0.2 {
		env["weather"] = "thunder"
	} else if rain > 0.2 {
		env["weather"] = "rain"
	}
	if dim != "" && dim != "overworld" {
		env["dim"] = dim
	}
	if usedSlots >= 36 {
		env["invFull"] = true
	} else if usedSlots >= 30 {
		env["invUsed"] = fmt.Sprintf("%d/36", usedSlots)
	}
	if evs := tb.drainReflexEvents(); len(evs) > 0 {
		env["reflex"] = evs
	}
	return env
}

type batchItemSpec struct {
	Item     string
	Count    int
	HasCount bool
	Slot     string
}

func parseBatchItems(args map[string]any) []batchItemSpec {
	raw, ok := args["items"].([]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make([]batchItemSpec, 0, len(raw))
	for _, el := range raw {
		switch v := el.(type) {
		case string:
			name := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(v)), "minecraft:")
			if name != "" {
				out = append(out, batchItemSpec{Item: name})
			}
		case map[string]any:
			name := strings.TrimPrefix(strings.ToLower(strArg(v, "item")), "minecraft:")
			if name == "" {
				name = strings.TrimPrefix(strings.ToLower(strArg(v, "name")), "minecraft:")
			}
			if name == "" {
				continue
			}
			spec := batchItemSpec{
				Item: name,
				Slot: strings.ToLower(strArg(v, "slot")),
			}
			if _, hasC := v["count"]; hasC {
				c := int(numArg(v, "count", 0))
				if c > 0 {
					spec.Count = c
					spec.HasCount = true
				}
			}
			out = append(out, spec)
		}
		if len(out) >= 16 {
			break
		}
	}
	return out
}

func parseBatchPositions(args map[string]any) [][3]int {
	raw, ok := args["positions"].([]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make([][3]int, 0, len(raw))
	for _, el := range raw {
		switch v := el.(type) {
		case []any:
			if len(v) < 3 {
				continue
			}
			fx := numArg(map[string]any{"v": v[0]}, "v", math.NaN())
			fy := numArg(map[string]any{"v": v[1]}, "v", math.NaN())
			fz := numArg(map[string]any{"v": v[2]}, "v", math.NaN())
			if math.IsNaN(fx) || math.IsNaN(fy) || math.IsNaN(fz) {
				continue
			}
			out = append(out, [3]int{int(math.Floor(fx)), int(math.Floor(fy)), int(math.Floor(fz))})
		case map[string]any:
			if hasXYZ(v) {
				out = append(out, [3]int{
					int(math.Floor(numArg(v, "x", 0))),
					int(math.Floor(numArg(v, "y", 0))),
					int(math.Floor(numArg(v, "z", 0))),
				})
			}
		}
		if len(out) >= 16 {
			break
		}
	}
	return out
}

func (tb *Toolbox) buildCombatAlert(beforeHP, afterHP float32, died bool) map[string]any {
	tb.World.Mu.RLock()
	px, py, pz := tb.World.X, tb.World.Y, tb.World.Z
	air := tb.World.Air
	onFire := tb.World.OnFire
	food := tb.World.Food
	onGround := tb.World.OnGround
	attackerID := tb.World.LastDamageAttackerID
	dmgRecent := time.Since(tb.World.LastDamageAt) <= 2*time.Second
	deathMsg := ""
	if died && time.Since(tb.World.LastDeathAt) <= 5*time.Second {
		deathMsg = tb.World.LastDeathMsg
	}
	type hostileEntry struct {
		Type string  `json:"type"`
		Pos  [3]int  `json:"pos"`
		Dist float64 `json:"dist"`
	}
	var attacker *hostileEntry
	if dmgRecent && attackerID != 0 {
		if e, ok := tb.World.Entities[attackerID]; ok && e != nil {
			nm := e.TypeName
			if e.PlayerName != "" {
				nm = "player:" + e.PlayerName
			}
			attacker = &hostileEntry{
				Type: nm,
				Pos:  [3]int{int(math.Floor(e.X)), int(math.Floor(e.Y)), int(math.Floor(e.Z))},
				Dist: math.Round(dist3(e.X, e.Y, e.Z, px, py, pz)*10) / 10,
			}
		}
	}
	var hostiles []hostileEntry
	for _, e := range tb.World.Entities {
		if e == nil || e.ID == tb.World.EntityID {
			continue
		}
		if !world.HostileNames[e.TypeName] && e.TypeName != "ender_dragon" {
			continue
		}
		d := dist3(e.X, e.Y, e.Z, px, py, pz)
		if d <= 12 {
			hostiles = append(hostiles, hostileEntry{
				Type: e.TypeName,
				Pos:  [3]int{int(math.Floor(e.X)), int(math.Floor(e.Y)), int(math.Floor(e.Z))},
				Dist: math.Round(d*10) / 10,
			})
		}
	}
	tb.World.Mu.RUnlock()

	bx, by, bz := int(math.Floor(px)), int(math.Floor(py)), int(math.Floor(pz))
	feetBlk := tb.World.GetBlockName(bx, by, bz)
	eyeBlk := tb.World.GetBlockName(bx, int(math.Floor(py+1.62)), bz)

	cause := "unknown"
	switch {
	case attacker != nil:
		if strings.HasPrefix(attacker.Type, "player:") {
			cause = "player_attack"
		} else {
			cause = "mob_attack"
		}
	case air <= 0 && (world.IsLiquid(eyeBlk) || world.IsLiquid(feetBlk)):
		cause = "drowning"
	case feetBlk == "lava" || eyeBlk == "lava":
		cause = "lava"
	case onFire:
		cause = "on_fire"
	case food <= 0:
		cause = "starvation"
	case world.IsSolid(eyeBlk):
		cause = "suffocation"
	case !onGround:
		cause = "fall"
	}

	sort.Slice(hostiles, func(i, j int) bool { return hostiles[i].Dist < hostiles[j].Dist })
	if len(hostiles) > 5 {
		hostiles = hostiles[:5]
	}
	alert := map[string]any{
		"hp":      int(math.Round(float64(afterHP))),
		"hpDelta": int(math.Round(float64(afterHP - beforeHP))),
		"cause":   cause,
	}
	if died {
		alert["died"] = true
		if deathMsg != "" {
			alert["deathMsg"] = deathMsg
		}
	}
	if attacker != nil {
		alert["attacker"] = attacker
	}
	// Only attach nearby hostiles when cause isn't purely environmental (avoids blaming wall-occluded mobs for drowning).
	isEnvCause := cause == "drowning" || cause == "lava" || cause == "starvation" || cause == "suffocation"
	if len(hostiles) > 0 && !isEnvCause {
		alert["hostiles"] = hostiles
	}
	return alert
}

func diffInvSummary(before, after map[string]int) map[string]int {
	delta := map[string]int{}
	for k, v := range after {
		if d := v - before[k]; d != 0 {
			delta[k] = d
		}
	}
	for k, v := range before {
		if _, ok := after[k]; !ok && v != 0 {
			delta[k] = -v
		}
	}
	return delta
}

func (tb *Toolbox) Mark(args map[string]any) map[string]any {
	act := strArg(args, "action")
	switch act {
	case "list":
		return map[string]any{"ok": true, "marks": tb.Marks.List()}
	case "save":
		name := truncateRunes(strArg(args, "name"), 16)
		if name == "" {
			return map[string]any{"ok": false, "reason": "missing_name"}
		}
		x, y, z := tb.World.Pos()
		note := truncateRunes(strArg(args, "note"), 40)
		return tb.Marks.Save(name, [3]int{int(math.Round(x)), int(math.Round(y)), int(math.Round(z))}, note)
	case "delete":
		name := truncateRunes(strArg(args, "name"), 16)
		return tb.Marks.Remove(name)
	}
	return map[string]any{"ok": false, "reason": "unknown_action"}
}

func (tb *Toolbox) isAdventure() bool {
	tb.World.Mu.RLock()
	defer tb.World.Mu.RUnlock()
	return tb.World.GameMode == "adventure"
}

func (tb *Toolbox) selectHotbar(slot int) {
	if slot < 0 || slot > 8 {
		return
	}
	tb.World.Mu.Lock()
	tb.World.HeldSlot = slot
	tb.World.Mu.Unlock()
	_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlaySetCarriedItem, pk.Short(slot)))
}

// syncInventoryNow fetches live Inventory & equipment SNBT from the server in a single RCON batch.
func (tb *Toolbox) syncInventoryNow() {
	if tb.RCON == nil || tb.RCON.Password == "" || tb.World == nil {
		return
	}
	res, err := tb.RCON.ExecBatch([]string{
		"data get entity " + tb.Username + " Inventory",
		"data get entity " + tb.Username + " equipment",
	})
	if err != nil {
		return
	}
	if len(res) >= 1 && res[0] != "" {
		tb.World.SyncInventoryFromSNBT(res[0])
	}
	if len(res) >= 2 && res[1] != "" {
		tb.World.SyncEquipmentFromSNBT(res[1])
	}
}

// playerInvSlotName converts a World.Inv index (5..45) to its Minecraft `/item` slot name.
func playerInvSlotName(invIdx int) string {
	switch {
	case invIdx >= 36 && invIdx <= 44:
		return fmt.Sprintf("hotbar.%d", invIdx-36)
	case invIdx >= 9 && invIdx <= 35:
		return fmt.Sprintf("inventory.%d", invIdx-9)
	case invIdx == 5:
		return "armor.head"
	case invIdx == 6:
		return "armor.chest"
	case invIdx == 7:
		return "armor.legs"
	case invIdx == 8:
		return "armor.feet"
	case invIdx == 45:
		return "weapon.offhand"
	default:
		return ""
	}
}

// findEmptyPlayerSlot finds an empty inventory slot index (preferring main inventory 9..35, then hotbar 36..44).
func (tb *Toolbox) findEmptyPlayerSlot() int {
	tb.World.Mu.RLock()
	defer tb.World.Mu.RUnlock()
	for i := 9; i <= 35; i++ {
		if tb.World.Inv[i].Count == 0 || tb.World.Inv[i].Name == "" {
			return i
		}
	}
	for i := 36; i <= 44; i++ {
		if tb.World.Inv[i].Count == 0 || tb.World.Inv[i].Name == "" {
			return i
		}
	}
	return -1
}

// findAnyPlayerSlot finds the HIGHEST-quality slot (enchantments + remaining durability,
// preferring hotbar on tie) across 9..44 matching pred.
func (tb *Toolbox) findAnyPlayerSlot(pred func(name string) bool) int {
	tb.World.Mu.RLock()
	defer tb.World.Mu.RUnlock()
	bestIdx := -1
	bestScore := -2
	// Check hotbar first so ties keep the hotbar slot.
	for i := 36; i <= 44; i++ {
		if tb.World.Inv[i].Count > 0 && pred(tb.World.Inv[i].Name) {
			if sc := world.SlotQualityScore(tb.World.Inv[i]); sc > bestScore {
				bestScore = sc
				bestIdx = i
			}
		}
	}
	for i := 9; i <= 35; i++ {
		if tb.World.Inv[i].Count > 0 && pred(tb.World.Inv[i].Name) {
			if sc := world.SlotQualityScore(tb.World.Inv[i]); sc > bestScore {
				bestScore = sc
				bestIdx = i
			}
		}
	}
	return bestIdx
}

// findWorstPlayerSlot finds the LOWEST-quality slot (unenchanted / most worn first,
// preferring main inventory on tie) across 9..44 matching pred — used by drop/offload.
func (tb *Toolbox) findWorstPlayerSlot(pred func(name string) bool) int {
	tb.World.Mu.RLock()
	defer tb.World.Mu.RUnlock()
	worstIdx := -1
	worstScore := 1 << 30
	for i := 9; i <= 44; i++ {
		if tb.World.Inv[i].Count > 0 && pred(tb.World.Inv[i].Name) {
			if sc := world.SlotQualityScore(tb.World.Inv[i]); sc < worstScore {
				worstScore = sc
				worstIdx = i
			}
		}
	}
	return worstIdx
}

func (tb *Toolbox) findWorstPlayerSlotByKeyword(raw string) int {
	kw := normalizeItemKeyword(raw)
	if kw == "" {
		return -1
	}
	if idx := tb.findWorstPlayerSlot(func(n string) bool { return n == kw }); idx >= 0 {
		return idx
	}
	return tb.findWorstPlayerSlot(func(n string) bool { return strings.Contains(n, kw) })
}

// normalizeItemKeyword strips an optional "minecraft:" prefix, any trailing "[...]" or " ("
// detail suffix copied from observe/invDetails (e.g. "shield[mending:1,unbreaking:3]"),
// and normalizes case/whitespace.
func normalizeItemKeyword(raw string) string {
	s := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(raw)), "minecraft:")
	if i := strings.IndexAny(s, "[("); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s
}

// findAnyPlayerSlotByKeyword prefers an exact item name match across the entire
// inventory (hotbar first, then main inventory) before falling back to substring match.
func (tb *Toolbox) findAnyPlayerSlotByKeyword(raw string) int {
	kw := normalizeItemKeyword(raw)
	if kw == "" {
		return -1
	}
	if idx := tb.findAnyPlayerSlot(func(n string) bool { return n == kw }); idx >= 0 {
		return idx
	}
	return tb.findAnyPlayerSlot(func(n string) bool { return strings.Contains(n, kw) })
}

// ensureInHotbarByKeyword prefers an exact item name match across the entire
// inventory (moving from main inventory to hotbar if needed) before falling back
// to a substring match, so e.g. "bucket" never picks "water_bucket" when "bucket" exists.
func (tb *Toolbox) ensureInHotbarByKeyword(raw string) int {
	kw := normalizeItemKeyword(raw)
	if kw == "" {
		return -1
	}
	if slot := tb.ensureInHotbar(func(n string) bool { return n == kw }); slot >= 0 {
		return slot
	}
	return tb.ensureInHotbar(func(n string) bool { return strings.Contains(n, kw) })
}

// movePlayerSlot moves or swaps srcIdx into dstIdx via pure MC 26.4.1 C2SPlayContainerClick
// (window 0), preserving all NBT/enchantments with zero RCON dependency.
func (tb *Toolbox) movePlayerSlot(srcIdx, dstIdx int) bool {
	if srcIdx == dstIdx {
		return true
	}
	if tb.Client != nil && srcIdx >= 5 && srcIdx <= 45 && dstIdx >= 5 && dstIdx <= 45 {
		// 1-packet atomic hotbar swap (mode=SWAP, winID=0) when either slot is in hotbar (36..44).
		if dstIdx >= 36 && dstIdx <= 44 {
			tb.clickContainerSlot(0, int16(srcIdx), int8(dstIdx-36), clickModeSwap)
			tb.syncInventoryNow()
			return true
		}
		if srcIdx >= 36 && srcIdx <= 44 {
			tb.clickContainerSlot(0, int16(dstIdx), int8(srcIdx-36), clickModeSwap)
			tb.syncInventoryNow()
			return true
		}
		// General 2-or-3-click pickup swap for any two non-hotbar slots (main inv / armor / offhand).
		tb.World.Mu.RLock()
		dstOccupied := tb.World.Inv[dstIdx].Count > 0 && tb.World.Inv[dstIdx].Name != ""
		tb.World.Mu.RUnlock()
		tb.clickContainerSlot(0, int16(srcIdx), 0, clickModePickup)
		tb.clickContainerSlot(0, int16(dstIdx), 0, clickModePickup)
		if dstOccupied {
			tb.clickContainerSlot(0, int16(srcIdx), 0, clickModePickup)
		}
		tb.syncInventoryNow()
		return true
	}

	if tb.RCON == nil || tb.RCON.Password == "" {
		return false
	}
	srcName := playerInvSlotName(srcIdx)
	dstName := playerInvSlotName(dstIdx)
	if srcName == "" || dstName == "" {
		return false
	}

	tb.World.Mu.RLock()
	dstEmpty := tb.World.Inv[dstIdx].Count == 0 || tb.World.Inv[dstIdx].Name == ""
	tb.World.Mu.RUnlock()

	if dstEmpty {
		if _, err := tb.RCON.ExecBatch([]string{
			fmt.Sprintf("item replace entity %s %s from entity %s %s", tb.Username, dstName, tb.Username, srcName),
			fmt.Sprintf("item replace entity %s %s with air", tb.Username, srcName),
		}); err != nil {
			return false
		}
		tb.syncInventoryNow()
		return true
	}

	// Swap using a temporary empty slot so nothing is ever lost or stripped of enchantments.
	// If all 36 main+hotbar slots are full, borrow weapon.offhand (slot 45) if it is empty.
	tmpIdx := tb.findEmptyPlayerSlot()
	if tmpIdx < 0 && srcIdx != 45 && dstIdx != 45 {
		tb.World.Mu.RLock()
		offEmpty := tb.World.Inv[45].Count == 0 || tb.World.Inv[45].Name == ""
		tb.World.Mu.RUnlock()
		if offEmpty {
			tmpIdx = 45
		}
	}
	if tmpIdx < 0 {
		return false
	}
	tmpName := playerInvSlotName(tmpIdx)
	if _, err := tb.RCON.ExecBatch([]string{
		fmt.Sprintf("item replace entity %s %s from entity %s %s", tb.Username, tmpName, tb.Username, dstName),
		fmt.Sprintf("item replace entity %s %s from entity %s %s", tb.Username, dstName, tb.Username, srcName),
		fmt.Sprintf("item replace entity %s %s from entity %s %s", tb.Username, srcName, tb.Username, tmpName),
		fmt.Sprintf("item replace entity %s %s with air", tb.Username, tmpName),
	}); err != nil {
		return false
	}
	tb.syncInventoryNow()
	return true
}

// ensureInHotbar finds a matching item in hotbar or main inventory; if in main inventory,
// moves/swaps it into the hotbar automatically and returns the hotbar slot (0..8) or -1.
func (tb *Toolbox) ensureInHotbar(pred func(string) bool) int {
	// Always pick the HIGHEST-quality matching item across the whole inventory (hotbar + main),
	// so an enchanted/fresh item in main inventory upgrades a plain/worn duplicate in the hotbar!
	invIdx := tb.findAnyPlayerSlot(pred)
	if invIdx < 0 {
		tb.syncInventoryNow()
		invIdx = tb.findAnyPlayerSlot(pred)
		if invIdx < 0 {
			return -1
		}
	}
	if invIdx >= 36 && invIdx <= 44 {
		return invIdx - 36
	}
	// Pick a weaker matching hotbar slot to replace first, else an empty hotbar slot, else slot 8.
	dstIdx := 44
	tb.World.Mu.RLock()
	replacedDup := false
	worstDupScore := 1 << 30
	for i := 36; i <= 44; i++ {
		if tb.World.Inv[i].Count > 0 && pred(tb.World.Inv[i].Name) {
			if sc := world.SlotQualityScore(tb.World.Inv[i]); sc < worstDupScore {
				worstDupScore = sc
				dstIdx = i
				replacedDup = true
			}
		}
	}
	if !replacedDup {
		for i := 36; i <= 44; i++ {
			if tb.World.Inv[i].Count == 0 || tb.World.Inv[i].Name == "" {
				dstIdx = i
				break
			}
		}
	}
	tb.World.Mu.RUnlock()
	if !tb.movePlayerSlot(invIdx, dstIdx) {
		return -1
	}
	return dstIdx - 36
}

func (tb *Toolbox) findNearestPlayer(maxDist float64) *world.Entity {
	px, py, pz := tb.World.Pos()
	tb.World.Mu.RLock()
	defer tb.World.Mu.RUnlock()
	var best *world.Entity
	bestDist := maxDist
	for _, e := range tb.World.Entities {
		if e.ID == tb.World.EntityID || e.TypeName != "player" {
			continue
		}
		d := dist3(e.X, e.Y, e.Z, px, py, pz)
		if d <= bestDist {
			bestDist = d
			cp := *e
			best = &cp
		}
	}
	return best
}

func parseEntityRefID(kw string) (int32, bool) {
	s := strings.ToLower(strings.TrimSpace(kw))
	if !strings.HasPrefix(s, "entity:") {
		return 0, false
	}
	id, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(s, "entity:")), 10, 32)
	if err != nil || id <= 0 {
		return 0, false
	}
	return int32(id), true
}

func (tb *Toolbox) findEntityByName(kw string, maxDist float64) *world.Entity {
	kw = strings.ToLower(strings.TrimSpace(kw))
	if kw == "" {
		return nil
	}
	px, py, pz := tb.World.Pos()
	tb.World.Mu.RLock()
	defer tb.World.Mu.RUnlock()
	if refID, ok := parseEntityRefID(kw); ok {
		if e, exists := tb.World.Entities[refID]; exists && e != nil && e.ID != tb.World.EntityID {
			if dist3(e.X, e.Y, e.Z, px, py, pz) <= maxDist {
				cp := *e
				return &cp
			}
		}
		return nil
	}
	var best *world.Entity
	bestDist := maxDist
	for _, e := range tb.World.Entities {
		if e.ID == tb.World.EntityID {
			continue
		}
		if strings.Contains(strings.ToLower(e.PlayerName), kw) || strings.Contains(strings.ToLower(e.TypeName), kw) {
			d := dist3(e.X, e.Y, e.Z, px, py, pz)
			if d <= bestDist {
				bestDist = d
				cp := *e
				best = &cp
			}
		}
	}
	return best
}

func (tb *Toolbox) findNearestHostile(maxDist float64, wanted string) *world.Entity {
	px, py, pz := tb.World.Pos()
	tb.World.Mu.RLock()
	defer tb.World.Mu.RUnlock()
	if refID, ok := parseEntityRefID(wanted); ok {
		if e, exists := tb.World.Entities[refID]; exists && e != nil && e.ID != tb.World.EntityID &&
			e.TypeName != "player" && e.TypeName != "item" && e.TypeName != "experience_orb" {
			if math.Abs(e.Y-py) <= 5 && dist3(e.X, e.Y, e.Z, px, py, pz) <= maxDist {
				cp := *e
				return &cp
			}
		}
		return nil
	}
	var best *world.Entity
	bestDist := maxDist
	for _, e := range tb.World.Entities {
		if !world.HostileNames[e.TypeName] {
			continue
		}
		if math.Abs(e.Y-py) > 5 {
			continue
		}
		if wanted != "" && !strings.Contains(strings.ToLower(e.TypeName), wanted) {
			continue
		}
		d := dist3(e.X, e.Y, e.Z, px, py, pz)
		if d <= bestDist {
			bestDist = d
			cp := *e
			best = &cp
		}
	}
	return best
}

func (tb *Toolbox) findBlocksMatching(match func(string) bool, radius, limit int) [][3]int {
	px, py, pz := tb.World.Pos()
	bx, by, bz := int(math.Floor(px)), int(math.Floor(py)), int(math.Floor(pz))
	eye := [3]int{bx, int(math.Floor(py + 1.62)), bz}
	win := spatial.Box{
		MinX: bx - radius, MinY: by - 4, MinZ: bz - radius,
		MaxX: bx + radius, MaxY: by + 5, MaxZ: bz + radius,
	}
	vis := spatial.BuildVisibilityMask(tb.World, win, eye)
	type cand struct {
		pos  [3]int
		dist float64
	}
	var cands []cand
	for dx := -radius; dx <= radius; dx++ {
		for dy := -4; dy <= 5; dy++ {
			for dz := -radius; dz <= radius; dz++ {
				x, y, z := bx+dx, by+dy, bz+dz
				if !vis.IsVisible(x, y, z) {
					continue
				}
				name := tb.World.GetBlockName(x, y, z)
				if match(name) {
					d := math.Sqrt(float64(dx*dx + dy*dy + dz*dz))
					if d <= float64(radius) {
						cands = append(cands, cand{pos: [3]int{x, y, z}, dist: d})
					}
				}
			}
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].dist < cands[j].dist })
	out := make([][3]int, 0, min(limit, len(cands)))
	for i := 0; i < len(cands) && i < limit; i++ {
		out = append(out, cands[i].pos)
	}
	return out
}

func (tb *Toolbox) findBlocksByKeyword(kw string, radius, limit int) [][3]int {
	kw = strings.ToLower(kw)
	return tb.findBlocksMatching(func(name string) bool {
		return strings.Contains(name, kw)
	}, radius, limit)
}

// surfaceY searches outward from refY (0, +1, -1, +2, -2...) so indoor/cave targets
// stay on the closest floor rather than snapping up onto the roof.
func (tb *Toolbox) surfaceY(x, refY, z int) int {
	for d := 0; d <= 8; d++ {
		if world.IsPassable(tb.World.GetBlockName(x, refY+d, z)) &&
			world.IsPassable(tb.World.GetBlockName(x, refY+d+1, z)) &&
			world.IsSolid(tb.World.GetBlockName(x, refY+d-1, z)) {
			return refY + d
		}
		if d > 0 && world.IsPassable(tb.World.GetBlockName(x, refY-d, z)) &&
			world.IsPassable(tb.World.GetBlockName(x, refY-d+1, z)) &&
			world.IsSolid(tb.World.GetBlockName(x, refY-d-1, z)) {
			return refY - d
		}
	}
	return refY
}

func dist3(x1, y1, z1, x2, y2, z2 float64) float64 {
	dx, dy, dz := x1-x2, y1-y2, z1-z2
	return math.Sqrt(dx*dx + dy*dy + dz*dz)
}

func hasXYZ(m map[string]any) bool {
	_, hx := m["x"]
	_, hy := m["y"]
	_, hz := m["z"]
	return hx && hy && hz
}

func strArg(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return strings.TrimSpace(s)
}

func numArg(m map[string]any, k string, def float64) float64 {
	raw, exists := m[k]
	if !exists || raw == nil {
		return def
	}
	var f float64
	switch v := raw.(type) {
	case float64:
		f = v
	case int:
		f = float64(v)
	case int64:
		f = float64(v)
	case json.Number:
		parsed, err := v.Float64()
		if err != nil {
			return def
		}
		f = parsed
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return def
		}
		f = parsed
	default:
		return def
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return def
	}
	return f
}

// formatWorldClock converts Minecraft dayTime (0..23999) into a neutral 24h in-world clock ("06:00".."23:59")
// and phase ("day"/"night") without any suggestive sunset/sunrise countdown.
func formatWorldClock(dt int64) (string, string) {
	dt = ((dt % 24000) + 24000) % 24000
	totalMins := ((dt + 6000) % 24000) * 60 / 1000
	clock := fmt.Sprintf("%02d:%02d", totalMins/60, totalMins%60)
	if dt >= 12500 && dt <= 23500 {
		return clock, "night"
	}
	return clock, "day"
}

func truncateRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}
