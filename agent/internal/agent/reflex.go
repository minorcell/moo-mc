package agent

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	pk "github.com/Tnze/go-mc/net/packet"
	"github.com/minorcell/moo-mc/agent/internal/motion"
	"github.com/minorcell/moo-mc/agent/internal/proto"
	"github.com/minorcell/moo-mc/agent/internal/spatial"
	"github.com/minorcell/moo-mc/agent/internal/tools"
	"github.com/minorcell/moo-mc/agent/internal/world"
)

// reflexLoop runs a lightweight, LLM-independent survival & autonomous combat daemon at 4Hz.
// - On lethal hazard (lava / drowning / low HP under attack / close creeper), it preempts any running tool.
// - When no tool is holding ActionMu, it runs hazard escape, low-HP retreat, autonomous self-defense, and auto-eat.
func (a *MooAgent) reflexLoop(ctx context.Context, tb *tools.Toolbox) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	var lastEatAt time.Time
	var lastDefendAt time.Time
	var lastRetreatAt time.Time
	var lastHazardLogAt time.Time
	var lastPreemptAt time.Time
	var lastMaintenanceAt time.Time

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		a.mu.RLock()
		paused := a.paused
		a.mu.RUnlock()
		if paused || tb == nil || tb.World == nil || tb.Ctrl == nil || tb.Client == nil {
			continue
		}

		// If a tool is currently running:
		// 1) Preempt immediately on lethal hazard.
		// 2) For non-lethal urgent eating during safe-point travel (Baritone isTemporary + isSafeToCancel),
		//    temporarily pause Goto, eat, and resume seamlessly without cancelling the tool call!
		if !tb.ActionMu.TryLock() {
			if time.Since(lastPreemptAt) >= 2*time.Second {
				if reason := lethalHazardReason(tb.World, tb.ActiveToolName()); reason != "" {
					if tb.CancelActiveTool() {
						lastPreemptAt = time.Now()
						msg := fmt.Sprintf("检测到危机（%s），已抢占中断当前动作自救", reason)
						a.Log("WARN", "[REFLEX] "+msg)
						tb.RecordReflexEvent(msg)
					}
					continue
				}
			}
			// Non-destructive temporary pause for mid-journey eating at a movement safe-point
			// ONLY while GotoGoal is actively walking between waypoints (never during chest/enchant/place/dig!).
			if tb.Ctrl.IsInGotoWalk() && time.Since(lastEatAt) >= 8*time.Second && tb.Ctrl.SafeToCancel() {
				tb.World.Mu.RLock()
				hp, food, posReady := tb.World.Health, tb.World.Food, tb.World.PositionReady
				mainBusy := tb.World.UsingMainHand || tb.World.DigActive
				prevSlot := tb.World.HeldSlot
				tb.World.Mu.RUnlock()
				if posReady && !mainBusy && hp > 0 && (food <= 14 || (hp <= 15 && food < 20)) {
					tb.Ctrl.PauseForTemporary()
					ok := tb.ReflexEat(ctx)
					// Restore previous hotbar slot so interrupted tool/walk keeps expected held item.
					if prevSlot >= 0 && prevSlot < 9 {
						_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlaySetCarriedItem, pk.Short(prevSlot)))
						tb.World.Mu.Lock()
						tb.World.HeldSlot = prevSlot
						tb.World.Mu.Unlock()
					}
					tb.Ctrl.ResumeFromTemporary()
					lastEatAt = time.Now()
					if ok {
						a.Log("SYS", fmt.Sprintf("[REFLEX] 临时暂停进食回血 (HP=%.0f, food=%d)，已自动续跑", hp, food))
					}
				}
			}
			continue
		}

		a.runReflexTick(ctx, tb, &lastEatAt, &lastDefendAt, &lastRetreatAt, &lastHazardLogAt)
		if time.Since(lastMaintenanceAt) >= 60*time.Second {
			lastMaintenanceAt = time.Now()
			tb.EnsureHotbarInvariants()
			tb.World.SaveVisitedChunks()
		}
		tb.ActionMu.Unlock()
	}
}

func lethalHazardReason(w *world.World, activeTool string) string {
	if w == nil {
		return ""
	}
	w.Mu.RLock()
	ready := w.PositionReady
	hp := w.Health
	air := w.Air
	px, py, pz := w.X, w.Y, w.Z
	selfID := w.EntityID
	recentDmg := !w.LastDamageAt.IsZero() && time.Since(w.LastDamageAt) < 3*time.Second
	closeCreeper := false
	for _, e := range w.Entities {
		if e == nil || e.ID == selfID || e.TypeName != "creeper" {
			continue
		}
		dx, dy, dz := e.X-px, e.Y-py, e.Z-pz
		if dx*dx+dy*dy+dz*dz <= 4.5*4.5 {
			closeCreeper = true
			break
		}
	}
	w.Mu.RUnlock()
	if !ready || hp <= 0 {
		return ""
	}
	ix, iy, iz := int(math.Floor(px)), int(math.Floor(py)), int(math.Floor(pz))
	feet := w.GetBlockName(ix, iy, iz)
	head := w.GetBlockName(ix, iy+1, iz)
	if (feet == "lava" || head == "lava") && w.EffectLevel(world.EffectFireResistance) == 0 {
		return "岩浆"
	}
	if isSuffocatingBlock(head) {
		return "窒息"
	}
	if feet == "water" || head == "water" {
		depth := waterDepthAbove(w, ix, iy, iz)
		preemptAir := int32(30 + depth*18)
		if preemptAir < 45 {
			preemptAir = 45
		} else if preemptAir > 160 {
			preemptAir = 160
		}
		if air <= preemptAir {
			return "溺水"
		}
	}
	if closeCreeper {
		return "近身苦力怕"
	}
	// Never cancel an active go() on low-HP damage (the agent may already be retreating via go!).
	if hp <= 8 && recentDmg && activeTool != "go" {
		return "残血受击"
	}
	return ""
}

func hasBowAndArrows(tb *tools.Toolbox) bool {
	if tb == nil || tb.World == nil {
		return false
	}
	inv := tb.World.InvSummary()
	if inv["bow"] <= 0 {
		return false
	}
	for name, cnt := range inv {
		if cnt > 0 && proto.ItemHasTag(name, proto.ItemTagArrow) {
			return true
		}
	}
	return false
}

func hasCombatWeapon(tb *tools.Toolbox) bool {
	if tb == nil || tb.World == nil {
		return false
	}
	inv := tb.World.InvSummary()
	hasArrows := false
	for name, cnt := range inv {
		if cnt <= 0 {
			continue
		}
		if proto.ItemHasTag(name, proto.ItemTagSword|proto.ItemTagAxe|proto.ItemTagSpear) || name == "trident" || name == "mace" {
			return true
		}
		if proto.ItemHasTag(name, proto.ItemTagArrow) {
			hasArrows = true
		}
	}
	return inv["bow"] > 0 && hasArrows
}

func (a *MooAgent) runReflexTick(
	ctx context.Context,
	tb *tools.Toolbox,
	lastEatAt, lastDefendAt, lastRetreatAt, lastHazardLogAt *time.Time,
) {
	w := tb.World
	w.Mu.RLock()
	ready := w.PositionReady
	hp := w.Health
	food := w.Food
	air := w.Air
	sleeping := w.Sleeping
	px, py, pz := w.X, w.Y, w.Z
	recentDmg := !w.LastDamageAt.IsZero() && time.Since(w.LastDamageAt) < 4*time.Second
	hasOffhandShield := w.Inv[45].Count > 0 && w.Inv[45].Name == "shield"

	now := time.Now()
	hasOffhandTotem := w.Inv[45].Count > 0 && w.Inv[45].Name == "totem_of_undying"
	hasTotemInInv := false
	for i := 9; i <= 44; i++ {
		if w.Inv[i].Count > 0 && w.Inv[i].Name == "totem_of_undying" {
			hasTotemInInv = true
			break
		}
	}
	var nearbyHostiles []world.Entity
	var nearbyCloud *world.Entity
	for _, e := range w.Entities {
		if e != nil && e.TypeName == "area_effect_cloud" {
			dx, dy, dz := e.X-px, e.Y-py, e.Z-pz
			if dx*dx+dz*dz <= 3.5*3.5 && math.Abs(dy) <= 2.2 {
				cp := *e
				nearbyCloud = &cp
			}
		}
		if !w.IsHostileEntityLocked(e, now) {
			continue
		}
		dx, dy, dz := e.X-px, e.Y-py, e.Z-pz
		if dx*dx+dy*dy+dz*dz <= 20.0*20.0 {
			nearbyHostiles = append(nearbyHostiles, *e)
		}
	}
	w.Mu.RUnlock()

	if !ready || hp <= 0 || sleeping {
		return
	}

	// 0. Emergency totem_of_undying auto-swap to offhand when HP <= 8 (no ActionMu re-lock).
	if hp <= 8 && !hasOffhandTotem && hasTotemInInv {
		if tb.EquipOffhandForReflex("totem_of_undying") {
			a.Log("SYS", "[REFLEX] 血量危急，自动将不死图腾切换至副手保命")
			tb.RecordReflexEvent("血量危急，已自动切换不死图腾至副手")
		}
	}

	// 0b. Escape dragon breath / lingering area_effect_cloud immediately!
	if nearbyCloud != nil && time.Since(*lastHazardLogAt) > 2*time.Second {
		*lastHazardLogAt = time.Now()
		w.Mu.Lock()
		w.CrisisSeq++
		w.Mu.Unlock()
		a.Log("SYS", "[REFLEX] 检测到龙息/滞留药水云，自动撤离伤害区域")
		tb.RecordReflexEvent("脚下有龙息/滞留伤害云，已自动脱离")
		invGoal := motion.NewGoalInvert(int(math.Floor(nearbyCloud.X)), int(math.Floor(nearbyCloud.Y)), int(math.Floor(nearbyCloud.Z)), 6.0)
		_ = tb.Ctrl.GotoGoal(ctx, invGoal, nil, 0, 2200*time.Millisecond)
		return
	}

	ix, iy, iz := int(math.Floor(px)), int(math.Floor(py)), int(math.Floor(pz))
	feetBlk := w.GetBlockName(ix, iy, iz)
	headBlk := w.GetBlockName(ix, iy+1, iz)

	// 0b2. Suffocation rescue: if head is buried in a full solid block (falling gravel/sand/stone),
	// immediately switch to best shovel/pickaxe and dig the head block open!
	if isSuffocatingBlock(headBlk) {
		if time.Since(*lastHazardLogAt) > 2*time.Second {
			*lastHazardLogAt = time.Now()
			msg := fmt.Sprintf("头部被 %s 埋压窒息，自动抬头挖开脱险", headBlk)
			a.Log("SYS", "[REFLEX] "+msg)
			tb.RecordReflexEvent(msg)
		}
		tb.Ctrl.Stop()
		if slot := findBestDigToolForBlock(w, headBlk); slot >= 0 {
			_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlaySetCarriedItem, pk.Short(slot)))
			w.Mu.Lock()
			w.HeldSlot = slot
			w.Mu.Unlock()
		}
		w.Mu.Lock()
		w.DigActive = true
		curYaw := w.Yaw
		heldName := w.Inv[36+w.HeldSlot].Name
		w.Mu.Unlock()
		defer func() {
			w.Mu.Lock()
			w.DigActive = false
			w.Mu.Unlock()
		}()
		tb.Ctrl.LookAngles(curYaw, -88.0)
		packed := world.EncodeBlockPos(ix, iy+1, iz)
		_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayPlayerAction, pk.VarInt(proto.PlayerActionStartDestroyBlock), pk.Long(packed), pk.Byte(0), pk.VarInt(tb.Ctrl.NextSeq())))
		_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayPunch))
		digMs := world.DigDurationMs(headBlk, heldName)
		if digMs > 2400 {
			digMs = 2400
		}
		deadline := time.Now().Add(time.Duration(digMs+120) * time.Millisecond)
		for time.Now().Before(deadline) && ctx.Err() == nil {
			if !isSuffocatingBlock(w.GetBlockName(ix, iy+1, iz)) {
				break
			}
			_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayPunch))
			time.Sleep(120 * time.Millisecond)
		}
		_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayPlayerAction, pk.VarInt(proto.PlayerActionStopDestroyBlock), pk.Long(packed), pk.Byte(0), pk.VarInt(tb.Ctrl.NextSeq())))
		return
	}

	// 0c. Cure lethal/debilitating status effects (Wither / Mining Fatigue / Levitation / Poison)
	// using milk_bucket (or honey_bottle for Poison) when available!
	if w.EffectLevel(world.EffectWither) > 0 || w.EffectLevel(world.EffectMiningFatigue) > 0 || w.EffectLevel(world.EffectLevitation) > 0 {
		if tb.DrinkForReflex(ctx, "milk_bucket") {
			a.Log("SYS", "[REFLEX] 检测到凋灵/挖掘疲劳/飘浮负面状态，自动喝牛奶清除")
			tb.RecordReflexEvent("自动喝牛奶清除负面状态")
			return
		}
	} else if w.EffectLevel(world.EffectPoison) > 0 {
		if tb.DrinkForReflex(ctx, "honey_bottle") || tb.DrinkForReflex(ctx, "milk_bucket") {
			a.Log("SYS", "[REFLEX] 检测到中毒状态，自动饮用蜂蜜/牛奶解毒")
			tb.RecordReflexEvent("自动解毒")
			return
		}
	}

	// 1. Hazard escape: ALL damaging blocks (lava, fire, magma_block, campfire, cactus, sweet_berry_bush,
	// wither_rose, pointed_dripstone) & movement traps (powder_snow, cobweb) via generated tags!
	w.Mu.RLock()
	onFire := w.OnFire
	w.Mu.RUnlock()
	hasFireRes := w.EffectLevel(world.EffectFireResistance) > 0
	belowBlk := w.GetBlockName(ix, iy-1, iz)
	inFireOrLava := !hasFireRes && (feetBlk == "lava" || headBlk == "lava" || feetBlk == "fire" || headBlk == "fire" || feetBlk == "soul_fire")
	hazardBlk, onHazardBlock := detectActiveBlockHazard(feetBlk, headBlk, belowBlk, hasFireRes)
	// In Overworld, use water_bucket at feet to extinguish fire/lava immediately, then scoop it back up!
	if (inFireOrLava || (onFire && !hasFireRes)) && w.DimName() == "overworld" && feetBlk != "water" && time.Since(*lastHazardLogAt) > 4*time.Second {
		if wbSlot := findHotbarSlotByName(w, "water_bucket"); wbSlot >= 0 {
			*lastHazardLogAt = time.Now()
			a.Log("SYS", "[REFLEX] 着火/触岩浆，自动脚下倒水灭火并收回水桶")
			tb.RecordReflexEvent("着火/触岩浆，自动使用水桶灭火")
			tb.Ctrl.Stop()
			_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlaySetCarriedItem, pk.Short(wbSlot)))
			w.Mu.Lock()
			w.HeldSlot = wbSlot
			w.UsingMainHand = true
			curYaw := w.Yaw
			w.Mu.Unlock()
			tb.Ctrl.LookAngles(curYaw, 88.0)
			time.Sleep(50 * time.Millisecond)
			_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayUseItem, pk.VarInt(0), pk.VarInt(tb.Ctrl.NextSeq()), pk.Float(curYaw), pk.Float(88.0)))
			time.Sleep(350 * time.Millisecond)
			// Scoop the water source back up.
			_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayUseItem, pk.VarInt(0), pk.VarInt(tb.Ctrl.NextSeq()), pk.Float(curYaw), pk.Float(88.0)))
			time.Sleep(100 * time.Millisecond)
			w.Mu.Lock()
			w.UsingMainHand = false
			w.Mu.Unlock()
			return
		}
	}
	if onHazardBlock {
		if safeTarget, ok := findNearestSafeEscape(w, ix, iy, iz); ok {
			w.Mu.Lock()
			w.CrisisSeq++
			w.Mu.Unlock()
			if time.Since(*lastHazardLogAt) > 3*time.Second {
				msg := fmt.Sprintf("脚下/身处危险方块 %s，自动脱离至 [%d,%d,%d]", hazardBlk, int(math.Floor(safeTarget.X)), int(math.Floor(safeTarget.Y)), int(math.Floor(safeTarget.Z)))
				a.Log("SYS", "[REFLEX] "+msg)
				tb.RecordReflexEvent(msg)
				*lastHazardLogAt = time.Now()
			}
			tb.Ctrl.SetTarget(&safeTarget)
			deadline := time.Now().Add(950 * time.Millisecond)
			for time.Now().Before(deadline) && ctx.Err() == nil {
				nx, ny, nz := w.Pos()
				nix, niy, niz := int(math.Floor(nx)), int(math.Floor(ny)), int(math.Floor(nz))
				nf := w.GetBlockName(nix, niy, niz)
				nh := w.GetBlockName(nix, niy+1, niz)
				nb := w.GetBlockName(nix, niy-1, niz)
				if _, stillBad := detectActiveBlockHazard(nf, nh, nb, hasFireRes); !stillBad {
					break
				}
				time.Sleep(60 * time.Millisecond)
			}
			tb.Ctrl.Stop()
			return
		}
	}

	if feetBlk == "water" || headBlk == "water" {
		depth := waterDepthAbove(w, ix, iy, iz)
		swimAir := int32(60 + depth*22)
		if swimAir < 120 {
			swimAir = 120
		} else if swimAir > 240 {
			swimAir = 240
		}
		if air < swimAir {
			if time.Since(*lastHazardLogAt) > 3*time.Second {
				a.Log("SYS", fmt.Sprintf("[REFLEX] 水下氧气偏低 (air=%d, 水深=%d)，自动上浮换气", air, depth))
				*lastHazardLogAt = time.Now()
			}
			upTarget := motion.Vec3{X: px, Y: py + 2.5, Z: pz}
			tb.Ctrl.SetTarget(&upTarget)
			time.Sleep(500 * time.Millisecond)
			tb.Ctrl.Stop()
			return
		}
	}

	// Find closest visible hostile (strict LOS check so we never break out of a safe house).
	eng := tb.Spatial
	if eng == nil {
		eng = spatial.NewEngine(w)
		tb.Spatial = eng
	}
	var closestThreat *world.Entity
	closestDist := 999.0
	visibleCloseCount := 0
	hasCloseCreeper := false
	for i := range nearbyHostiles {
		e := &nearbyHostiles[i]
		d := math.Sqrt((e.X-px)*(e.X-px) + (e.Y-py)*(e.Y-py) + (e.Z-pz)*(e.Z-pz))
		if e.TypeName == "creeper" && d <= 5.0 {
			hasCloseCreeper = true
		}
		los := eng.RaycastLOS(px, py+1.62, pz, int(math.Floor(e.X)), int(math.Floor(e.Y+1.0)), int(math.Floor(e.Z)))
		if los.Clear {
			if d <= 9.0 {
				visibleCloseCount++
			}
			if d < closestDist {
				closestDist = d
				closestThreat = e
			}
		}
	}

	// 0d. Auto-equip best shield to offhand when facing a visible threat (unless critical-HP totem takes priority).
	if closestThreat != nil && (hp > 8 || !hasTotemInInv) {
		w.Mu.RLock()
		offSlot := w.Inv[45]
		curShieldScore := -1
		if offSlot.Count > 0 && offSlot.Name == "shield" {
			curShieldScore = world.SlotQualityScore(offSlot)
		}
		hasBetterShield := false
		for i := 9; i <= 44; i++ {
			s := w.Inv[i]
			if s.Count > 0 && s.Name == "shield" && world.SlotQualityScore(s) > curShieldScore {
				hasBetterShield = true
				break
			}
		}
		w.Mu.RUnlock()
		if hasBetterShield && tb.EquipOffhandForReflex("shield") {
			a.Log("SYS", "[REFLEX] 遇敌自动将最佳盾牌装备至副手")
			tb.RecordReflexEvent("遇敌自动将最佳盾牌装备至副手")
			hasOffhandShield = true
		}
	}

	// 2. Low-HP / multi-mob encirclement / DoT / Warden / close-creeper retreat.
	// Never melee-fight a Warden autonomously: sneak and quietly back away!
	if closestThreat != nil && closestThreat.TypeName == "warden" {
		if time.Since(*lastRetreatAt) >= 4*time.Second {
			*lastRetreatAt = time.Now()
			a.Log("SYS", "[REFLEX] 检测到监守者 (warden)，潜行静默撤离")
			tb.RecordReflexEvent("检测到监守者，已潜行撤离")
			tb.Ctrl.SetSneak(true)
			invGoal := motion.NewGoalInvert(int(math.Floor(closestThreat.X)), int(math.Floor(closestThreat.Y)), int(math.Floor(closestThreat.Z)), 18.0)
			_ = tb.Ctrl.GotoGoal(ctx, invGoal, nil, 0, 3500*time.Millisecond)
			tb.Ctrl.SetSneak(false)
		}
		return
	}

	// Emergency golden apple / enchanted golden apple (CanAlwaysEat == true) works even at food == 20!
	if hp <= 10 && time.Since(*lastEatAt) >= 4*time.Second {
		inv := w.InvSummary()
		for _, gapp := range []string{"golden_apple", "enchanted_golden_apple"} {
			if inv[gapp] > 0 {
				*lastEatAt = time.Now()
				res := tb.Use(ctx, map[string]any{"action": "eat", "item": gapp})
				if ok, _ := res["ok"].(bool); ok {
					msg := fmt.Sprintf("危急回血: 自动食用 %s (HP=%.0f)", gapp, hp)
					a.Log("SYS", "[REFLEX] "+msg)
					tb.RecordReflexEvent(msg)
				}
				break
			}
		}
	}

	// First-principles TTL / DPS-driven retreat:
	// Observed DPS from the 4s damage window automatically accounts for armor, enchants,
	// difficulty, Fire Resistance, mob count, and DoTs — zero magic per-mob thresholds!
	// Trigger retreat if:
	//   - Observed TTL = HP / DPS <= 4.0s (not enough time to survive trading blows)
	//   - Recent 1.5s burst damage >= 6.0 HP (heavy spike while still under fire)
	//   - Hard safety floor HP < 8.0, unarmed under threat, or close creeper without shield
	dps, burst := w.RecentDPS()
	ttl := 999.0
	if dps > 0.25 {
		ttl = float64(hp) / dps
	}
	highThreatDPS := (ttl <= 4.0) || (burst >= 6.0)

	armed := hasCombatWeapon(tb)
	shouldRetreat := closestThreat != nil &&
		(((highThreatDPS || hp < 8.0) && closestDist <= 14.0) ||
			(!armed && (recentDmg || closestDist <= 6.0)) ||
			(hasCloseCreeper && !hasOffhandShield && hp < 14))
	if shouldRetreat && time.Since(*lastRetreatAt) >= 3*time.Second {
		*lastRetreatAt = time.Now()
		// Compute inverse-distance weighted threat centroid across ALL nearby hostiles
		// and detect if any visible threat is ranged (so we prioritize Break-LOS cover!).
		var sumW, cx, cy, cz float64
		var rangedThreats []world.Entity
		for i := range nearbyHostiles {
			e := &nearbyHostiles[i]
			d := math.Sqrt((e.X-px)*(e.X-px) + (e.Y-py)*(e.Y-py) + (e.Z-pz)*(e.Z-pz))
			if d < 0.5 {
				d = 0.5
			}
			wt := 1.0 / (d * d)
			cx += e.X * wt
			cy += e.Y * wt
			cz += e.Z * wt
			sumW += wt
			if isRangedAimerType(e.TypeName) || e.TypeName == "ghast" || e.TypeName == "witch" {
				rangedThreats = append(rangedThreats, *e)
			}
		}
		if sumW > 0 {
			cx /= sumW
			cy /= sumW
			cz /= sumW
		} else {
			cx, cy, cz = closestThreat.X, closestThreat.Y, closestThreat.Z
		}
		// Increment CrisisSeq to invalidate stale pre-crisis LLM plans, and mark Retreating
		// so 20Hz tick reflex drops offhand shield (sprint-flee 5.6 m/s vs shield-walk 0.86 m/s).
		w.Mu.Lock()
		w.CrisisSeq++
		w.Retreating = true
		dropShield := w.ReflexShieldUp
		if dropShield {
			w.ReflexShieldUp = false
		}
		w.Mu.Unlock()
		if dropShield {
			_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayPlayerAction, pk.VarInt(proto.PlayerActionReleaseUseItem), pk.Long(0), pk.Byte(0), pk.VarInt(tb.Ctrl.NextSeq())))
		}
		defer func() {
			w.Mu.Lock()
			w.Retreating = false
			w.Mu.Unlock()
		}()

		reasonTag := fmt.Sprintf("HP=%.0f", hp)
		if dps > 0.25 {
			reasonTag = fmt.Sprintf("HP=%.0f, DPS=%.1f/s, TTL=%.1fs", hp, dps, ttl)
		}
		// When facing ranged threats (blazes/skeletons/ghasts), prefer Break-LOS cover around a corner/pillar
		// over running straight down an open corridor!
		if len(rangedThreats) > 0 {
			if rx, ry, rz, blocked, ok := findRetreatTargetWithLOS(w, eng, px, py, pz, nearbyHostiles, rangedThreats); ok && blocked > 0 {
				msg := fmt.Sprintf("面对 %s 等 %d 敌 (%s)，全速撤退至掩体后切断视线", closestThreat.TypeName, max(1, visibleCloseCount), reasonTag)
				a.Log("SYS", "[REFLEX] "+msg)
				tb.RecordReflexEvent(msg)
				mv := tb.Ctrl.Goto(ctx, rx, ry, rz, 1.5, 3200*time.Millisecond)
				if mv.OK || mv.Moved >= 3.0 {
					return
				}
			}
		}

		invGoal := motion.NewGoalInvert(int(math.Floor(cx)), int(math.Floor(cy)), int(math.Floor(cz)), 14.0)
		msg := fmt.Sprintf("面对 %s 等 %d 敌 (%s)，全速寻路撤退脱离包围", closestThreat.TypeName, max(1, visibleCloseCount), reasonTag)
		a.Log("SYS", "[REFLEX] "+msg)
		tb.RecordReflexEvent(msg)
		mv := tb.Ctrl.GotoGoal(ctx, invGoal, nil, 0, 3500*time.Millisecond)
		if !mv.OK {
			if rx, ry, rz, ok := findRetreatTarget(w, px, py, pz, nearbyHostiles); ok {
				_ = tb.Ctrl.Goto(ctx, rx, ry, rz, 2.0, 2800*time.Millisecond)
			}
		}
		return
	}

	// 3. Autonomous self-defense:
	// - Close melee/mid threats: <= 5.5m (8.5m if recently damaged)
	// - Ranged threats (blazes/skeletons/ghasts/pillagers) up to 20m when armed with bow+arrows
	engageRadius := 5.5
	if recentDmg {
		engageRadius = 8.5
	}
	isRangedCounter := closestThreat != nil && closestDist > engageRadius && closestDist <= 20.0 &&
		hp >= 10 && hasBowAndArrows(tb) &&
		(isRangedAimerType(closestThreat.TypeName) || closestThreat.TypeName == "ghast" || recentDmg)
	if closestThreat != nil && (closestDist <= engageRadius || isRangedCounter) && hp >= 8 && armed && time.Since(*lastDefendAt) >= 2*time.Second {
		*lastDefendAt = time.Now()
		beforeInv := w.InvSummary()
		res := tb.Use(ctx, map[string]any{
			"action": "attack",
			"target": fmt.Sprintf("entity:%d", closestThreat.ID),
		})
		defeated, _ := res["defeated"].(bool)
		mode, _ := res["mode"].(string)
		if mode == "" {
			mode = "melee"
		}
		var msg string
		if defeated {
			afterInv := w.InvSummary()
			var gained []string
			for k, v := range afterInv {
				if diff := v - beforeInv[k]; diff > 0 {
					gained = append(gained, fmt.Sprintf("%s×%d", k, diff))
				}
			}
			remDrops := 0
			if ds, ok := res["drops"].([]map[string]any); ok {
				remDrops = len(ds)
			}
			msg = fmt.Sprintf("自主反击并击杀 %s (%s)", closestThreat.TypeName, mode)
			if len(gained) > 0 {
				msg += "，已拾取 " + strings.Join(gained, "、")
			}
			if remDrops > 0 {
				msg += fmt.Sprintf("（地面仍有 %d 处掉落物）", remDrops)
			} else {
				msg += "（地面无剩余掉落）"
			}
		} else {
			msg = fmt.Sprintf("自主反击 %s (%s, 距离 %.1fm)", closestThreat.TypeName, mode, closestDist)
		}
		a.Log("SYS", "[REFLEX] "+msg)
		tb.RecordReflexEvent(msg)
		return
	}

	// 4. Auto-eat to heal when hurt or hungry and no melee-range hostile is right on top of us.
	needEat := (hp <= 15 && food < 20) || food <= 12
	if needEat && (closestThreat == nil || closestDist > 3.5) && time.Since(*lastEatAt) >= 6*time.Second {
		*lastEatAt = time.Now()
		res := tb.Use(ctx, map[string]any{"action": "eat"})
		if ok, _ := res["ok"].(bool); ok {
			if already, _ := res["alreadyFull"].(bool); !already {
				msg := fmt.Sprintf("自动进食回血: %v (HP=%.0f, food=%v)", res["ate"], hp, res["food"])
				a.Log("SYS", "[REFLEX] "+msg)
				tb.RecordReflexEvent(msg)
			}
		}
	}
}

// findRetreatTargetWithLOS searches nearby standable spots (4..12 blocks) and picks the best cover
// that breaks line-of-sight against ranged threats while maximizing separation from melee hostiles.
func findRetreatTargetWithLOS(w *world.World, eng *spatial.Engine, px, py, pz float64, hostiles, ranged []world.Entity) (float64, float64, float64, int, bool) {
	if eng == nil || len(ranged) == 0 {
		return 0, 0, 0, 0, false
	}
	baseY := int(math.Floor(py))
	bestScore := -1e9
	var bestX, bestY, bestZ float64
	bestBlocked := 0
	found := false

	for _, dist := range []float64{5, 8, 11} {
		for deg := 0.0; deg < 360.0; deg += 30.0 {
			ang := deg * math.Pi / 180.0
			tx := int(math.Floor(px + math.Cos(ang)*dist))
			tz := int(math.Floor(pz + math.Sin(ang)*dist))
			for dy := 0; dy <= 2; dy++ {
				for _, sign := range []int{1, -1} {
					if dy == 0 && sign == -1 {
						continue
					}
					ty := baseY + dy*sign
					below := w.GetBlockName(tx, ty-1, tz)
					feet := w.GetBlockName(tx, ty, tz)
					head := w.GetBlockName(tx, ty+1, tz)
					if !world.IsSolid(below) || world.IsDamageHazard(below) ||
						!world.IsPassable(feet) || world.IsDamageHazard(feet) || feet == "lava" ||
						!world.IsPassable(head) || head == "lava" {
						continue
					}
					// Score: +25 per ranged threat with broken LOS + min hostile separation - travel distance
					blocked := 0
					for _, re := range ranged {
						los := eng.RaycastLOS(float64(tx)+0.5, float64(ty)+1.62, float64(tz)+0.5, int(math.Floor(re.X)), int(math.Floor(re.Y+1.0)), int(math.Floor(re.Z)))
						if !los.Clear {
							blocked++
						}
					}
					minHostileDist := 99.0
					for _, h := range hostiles {
						hd := math.Hypot(float64(tx)+0.5-h.X, float64(tz)+0.5-h.Z)
						if hd < minHostileDist {
							minHostileDist = hd
						}
					}
					if minHostileDist < 3.0 {
						continue
					}
					score := float64(blocked)*25.0 + minHostileDist*1.5 - dist*0.4
					if score > bestScore {
						bestScore = score
						bestX, bestY, bestZ = float64(tx)+0.5, float64(ty), float64(tz)+0.5
						bestBlocked = blocked
						found = true
					}
				}
			}
		}
	}
	return bestX, bestY, bestZ, bestBlocked, found
}

func findRetreatTarget(w *world.World, px, py, pz float64, hostiles []world.Entity) (float64, float64, float64, bool) {
	if len(hostiles) == 0 {
		return 0, 0, 0, false
	}
	var ax, az float64
	for _, e := range hostiles {
		dx, dz := px-e.X, pz-e.Z
		d := math.Hypot(dx, dz)
		if d < 0.1 {
			d = 0.1
		}
		ax += dx / (d * d)
		az += dz / (d * d)
	}
	norm := math.Hypot(ax, az)
	if norm < 1e-4 {
		ax, az = 1, 0
	} else {
		ax /= norm
		az /= norm
	}
	baseAngle := math.Atan2(az, ax)
	baseY := int(math.Floor(py))

	for _, dist := range []float64{12, 9, 6} {
		for _, degOff := range []float64{0, 30, -30, 60, -60, 90, -90} {
			ang := baseAngle + degOff*math.Pi/180.0
			tx := int(math.Floor(px + math.Cos(ang)*dist))
			tz := int(math.Floor(pz + math.Sin(ang)*dist))
			for dy := 0; dy <= 3; dy++ {
				for _, sign := range []int{1, -1} {
					if dy == 0 && sign == -1 {
						continue
					}
					ty := baseY + dy*sign
					below := w.GetBlockName(tx, ty-1, tz)
					feet := w.GetBlockName(tx, ty, tz)
					head := w.GetBlockName(tx, ty+1, tz)
					if world.IsSolid(below) && !world.IsDamageHazard(below) && !world.IsMovementTrap(below) &&
						world.IsPassable(feet) && !world.IsDamageHazard(feet) && !world.IsMovementTrap(feet) &&
						world.IsPassable(head) && !world.IsDamageHazard(head) && !world.IsMovementTrap(head) {
						return float64(tx) + 0.5, float64(ty), float64(tz) + 0.5, true
					}
				}
			}
		}
	}
	return 0, 0, 0, false
}

// isFireBasedHazard reports blocks whose damage is completely negated by Fire Resistance.
func isFireBasedHazard(name string) bool {
	switch name {
	case "lava", "fire", "soul_fire", "magma_block", "campfire", "soul_campfire":
		return true
	}
	return false
}

// detectActiveBlockHazard checks feet, head, and supporting block below against the generated
// BlockTagDamaging + IsMovementTrap tables so the reflex layer immediately steps off magma_block,
// campfire, cactus, sweet_berry_bush, wither_rose, powder_snow, lava, and fire.
func detectActiveBlockHazard(feet, head, below string, hasFireRes bool) (string, bool) {
	check := func(b string) bool {
		if b == "" {
			return false
		}
		if hasFireRes && isFireBasedHazard(b) {
			return false
		}
		return world.IsDamageHazard(b) || world.IsMovementTrap(b)
	}
	if check(feet) {
		return feet, true
	}
	if check(head) {
		return head, true
	}
	if check(below) {
		return below, true
	}
	return "", false
}

func findNearestSafeEscape(w *world.World, ix, iy, iz int) (motion.Vec3, bool) {
	bestDist2 := 999
	var best motion.Vec3
	found := false
	for dy := -1; dy <= 1; dy++ {
		for dx := -2; dx <= 2; dx++ {
			for dz := -2; dz <= 2; dz++ {
				if dx == 0 && dz == 0 && dy == 0 {
					continue
				}
				tx, ty, tz := ix+dx, iy+dy, iz+dz
				below := w.GetBlockName(tx, ty-1, tz)
				feet := w.GetBlockName(tx, ty, tz)
				head := w.GetBlockName(tx, ty+1, tz)
				if !world.IsSolid(below) || world.IsDamageHazard(below) || world.IsMovementTrap(below) {
					continue
				}
				if !world.IsPassable(feet) || world.IsDamageHazard(feet) || world.IsMovementTrap(feet) {
					continue
				}
				if !world.IsPassable(head) || world.IsDamageHazard(head) || world.IsMovementTrap(head) {
					continue
				}
				d2 := dx*dx + dy*dy + dz*dz
				if d2 < bestDist2 {
					bestDist2 = d2
					best = motion.Vec3{X: float64(tx) + 0.5, Y: float64(ty), Z: float64(tz) + 0.5}
					found = true
				}
			}
		}
	}
	return best, found
}

// equipBestMeleeForReflex picks the highest-damage + highest-enchantment melee weapon in hotbar
// using MC 26.4.1 ItemRuntimeProps.AttackDamage + SlotQualityScore, returning the equipped item name.
func equipBestMeleeForReflex(tb *tools.Toolbox) string {
	tb.World.Mu.RLock()
	bestSlot := -1
	bestScore := 0
	bestName := tb.World.Inv[36+tb.World.HeldSlot].Name
	for s := 0; s < 9; s++ {
		sl := tb.World.Inv[36+s]
		name := sl.Name
		if sl.Count <= 0 || name == "" {
			continue
		}
		isMelee := proto.ItemHasTag(name, proto.ItemTagSword|proto.ItemTagAxe|proto.ItemTagSpear) ||
			name == "trident" || name == "mace"
		if !isMelee {
			continue
		}
		dmg := 4.0
		if ip, ok := proto.ItemProps(name); ok && ip.AttackDamage > 0 {
			dmg = float64(ip.AttackDamage)
		}
		// Prefer swords slightly over slower axes on equal base damage, plus enchant/durability bonus.
		sc := int(dmg * 100)
		if proto.ItemHasTag(name, proto.ItemTagSword) {
			sc += 150
		}
		sc += world.SlotQualityScore(sl) / 20
		if sc > bestScore {
			bestScore = sc
			bestSlot = s
			bestName = name
		}
	}
	curSlot := tb.World.HeldSlot
	tb.World.Mu.RUnlock()
	if bestSlot >= 0 && bestSlot != curSlot {
		tb.World.Mu.Lock()
		tb.World.HeldSlot = bestSlot
		tb.World.Mu.Unlock()
		_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlaySetCarriedItem, pk.Short(bestSlot)))
	}
	return bestName
}

func meleeCooldownForItem(name string) time.Duration {
	if ip, ok := proto.ItemProps(name); ok && ip.AttackSpeed != 0 {
		eff := 4.0 + float64(ip.AttackSpeed)
		if eff < 0.25 {
			eff = 0.25
		}
		return time.Duration(math.Round(1000.0/eff))*time.Millisecond + 30*time.Millisecond
	}
	return 650 * time.Millisecond
}

func isHollowTrapBlock(name string) bool {
	return name == "hopper" || name == "composter" || proto.BlockHasTag(name, proto.BlockTagCauldron)
}

func isIncomingProjectileType(name string) bool {
	return proto.EntityHasTag(name, proto.EntityTagImpactProjectile) || name == "shulker_bullet"
}

// newTickReflex returns a lightweight 20Hz zero-lock reflex callback executed on every physics tick
// BEFORE C2SPlayMovePlayerPosRot so look changes share the single per-tick movement packet:
// 1. Bat incoming ghast fireballs back toward the ghast
// 2. Raise offhand shield facing incoming MOVING projectiles (arrows / blaze fireballs),
//    strictly coordinated with main-hand eat/bow/dig via World.UsingMainHand & ReflexShieldUp
// 3. Drive-by melee strike on non-creeper hostiles within 3.2m without stopping travel
// 4. Jump out of hollow trap blocks (hopper/composter/cauldron)
func (a *MooAgent) newTickReflex(tb *tools.Toolbox) func() {
	var (
		lastFireballSwingAt time.Time
		lastDriveByAt       time.Time
		lastHollowJumpAt    time.Time
		lastClutchAt        time.Time
		lastPearlRescueAt   time.Time
		clutchScoopAt       time.Time
		clutchScoopPending  bool
		clutchPrevSlot      = -1
		shieldUpUntil       time.Time
		lastShieldLogAt     time.Time
		prevProjPos         = make(map[int32][3]float64)
	)

	return func() {
		if tb == nil || tb.World == nil || tb.Client == nil || tb.Ctrl == nil {
			return
		}
		a.mu.RLock()
		paused := a.paused
		a.mu.RUnlock()
		if paused {
			return
		}

		now := time.Now()
		w := tb.World
		w.Mu.RLock()
		if !w.PositionReady || w.Health <= 0 || w.Sleeping {
			w.Mu.RUnlock()
			return
		}
		px, py, pz := w.X, w.Y, w.Z
		vy := w.VY
		onGround := w.OnGround
		curYaw, curPitch := w.Yaw, w.Pitch
		curSlot := w.HeldSlot
		dim := strings.TrimPrefix(strings.TrimSpace(w.Dimension), "minecraft:")
		eyeY := py + 1.62
		usingMainHand := w.UsingMainHand || w.DigActive
		shieldRaised := w.ReflexShieldUp
		retreating := w.Retreating
		hasOffhandShield := w.Inv[45].Count > 0 && w.Inv[45].Name == "shield" && !w.IsItemOnCooldownLocked("shield", now) && !retreating
		pearlReady := !w.IsItemOnCooldownLocked("ender_pearl", now)
		heldName := w.Inv[36+w.HeldSlot].Name

		var nearFireball *world.Entity
		bestFBDist := 7.5
		var nearestGhast *world.Entity
		bestGhastDist := 40.0
		var nearProj *world.Entity
		bestProjDist := 12.0
		var nearAimer *world.Entity
		bestAimerDist := 18.0
		var driveByHostile *world.Entity
		bestDriveByDist := 3.2
		var nearbyEndermen []world.Entity
		seenProj := make(map[int32]bool, len(prevProjPos))

		for _, e := range w.Entities {
			if e == nil || e.ID == w.EntityID {
				continue
			}
			dx, dy, dz := e.X-px, e.Y-eyeY, e.Z-pz
			d := math.Sqrt(dx*dx + dy*dy + dz*dz)
			if e.TypeName == "enderman" && d <= 32.0 && !w.IsHostileEntityLocked(e, now) {
				nearbyEndermen = append(nearbyEndermen, *e)
			}
			if proto.EntityHasTag(e.TypeName, proto.EntityTagRedirectableProjectile) && d < bestFBDist {
				bestFBDist = d
				cp := *e
				nearFireball = &cp
			} else if e.TypeName == "ghast" && d < bestGhastDist {
				bestGhastDist = d
				cp := *e
				nearestGhast = &cp
			}
			if hasOffhandShield && isIncomingProjectileType(e.TypeName) && d < bestProjDist {
				seenProj[e.ID] = true
				curPos := [3]float64{e.X, e.Y, e.Z}
				approaching := true
				if prev, existed := prevProjPos[e.ID]; existed {
					vx, vy, vz := curPos[0]-prev[0], curPos[1]-prev[1], curPos[2]-prev[2]
					speedSq := vx*vx + vy*vy + vz*vz
					if speedSq < 0.0025 {
						approaching = false
					} else {
						dot := vx*(-dx) + vy*(-dy) + vz*(-dz)
						if dot <= 0 {
							approaching = false
						}
					}
				}
				prevProjPos[e.ID] = curPos
				if approaching {
					bestProjDist = d
					cp := *e
					nearProj = &cp
				}
			}
			// Pre-raise offhand shield when a skeleton/stray/bogged/pillager/blaze is drawing/charged
			// (covers vanilla's 5-tick = 250ms shield activation warmup before the shot lands!).
			if hasOffhandShield && e.Aiming && isRangedAimerType(e.TypeName) && d < bestAimerDist {
				bestAimerDist = d
				cp := *e
				nearAimer = &cp
			}
			if !usingMainHand && w.IsHostileEntityLocked(e, now) && e.TypeName != "creeper" {
				hd := math.Sqrt((e.X-px)*(e.X-px) + (e.Y-py)*(e.Y-py) + (e.Z-pz)*(e.Z-pz))
				if hd < bestDriveByDist {
					bestDriveByDist = hd
					cp := *e
					driveByHostile = &cp
				}
			}
		}
		w.Mu.RUnlock()

		for id := range prevProjPos {
			if !seenProj[id] {
				delete(prevProjPos, id)
			}
		}

		// 0. Complete pending MLG water/powder-snow scoop once safely landed.
		if clutchScoopPending && now.After(clutchScoopAt) {
			feetBlk := w.GetBlockName(int(math.Floor(px)), int(math.Floor(py)), int(math.Floor(pz)))
			if onGround || feetBlk == "water" || feetBlk == "powder_snow" || now.After(clutchScoopAt.Add(1200*time.Millisecond)) {
				clutchScoopPending = false
				if feetBlk == "water" || feetBlk == "powder_snow" {
					w.Mu.Lock()
					w.Pitch = 90.0
					w.Mu.Unlock()
					_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayMovePlayerRot, pk.Float(curYaw), pk.Float(90.0), pk.Byte(1)))
					_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayUseItem, pk.VarInt(0), pk.VarInt(tb.Ctrl.NextSeq()), pk.Float(curYaw), pk.Float(90.0)))
				}
				if clutchPrevSlot >= 0 && clutchPrevSlot < 9 && clutchPrevSlot != curSlot {
					_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlaySetCarriedItem, pk.Short(clutchPrevSlot)))
					w.Mu.Lock()
					w.HeldSlot = clutchPrevSlot
					w.Mu.Unlock()
				}
				clutchPrevSlot = -1
			}
		}

		// 0b. High-fall survival: MLG water/cushion clutch when solid ground is 1..4 blocks below,
		// OR Ender Pearl rescue when falling into void / deep abyss with no floor below!
		if !onGround && vy < -0.45 && !usingMainHand {
			ix, iy, iz := int(math.Floor(px)), int(math.Floor(py)), int(math.Floor(pz))
			feetBlk := w.GetBlockName(ix, iy, iz)
			inSafeMedium := feetBlk == "water" || feetBlk == "cobweb" || feetBlk == "powder_snow" || world.IsClimbable(feetBlk)
			if !inSafeMedium {
				// 0b-1. MLG Clutch when landing surface is 1..4 blocks below and falling fast enough to take damage.
				if vy < -0.55 && now.Sub(lastClutchAt) >= 1500*time.Millisecond {
					if landY, ok := findFallLandingBlock(w, ix, iy, iz, 4); ok {
						if cSlot, cItem := findClutchHotbarSlot(w, dim == "the_nether"); cSlot >= 0 {
							lastClutchAt = now
							clutchPrevSlot = curSlot
							if cSlot != curSlot {
								_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlaySetCarriedItem, pk.Short(cSlot)))
								w.Mu.Lock()
								w.HeldSlot = cSlot
								w.Mu.Unlock()
							}
							w.Mu.Lock()
							w.Pitch = 90.0
							w.Mu.Unlock()
							_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayMovePlayerRot, pk.Float(curYaw), pk.Float(90.0), pk.Byte(0)))
							_ = tb.Client.WritePacket(pk.Marshal(
								proto.C2SPlayUseItemOn, pk.VarInt(0),
								pk.Long(world.EncodeBlockPos(ix, landY, iz)),
								pk.VarInt(1), pk.Float(0.5), pk.Float(1.0), pk.Float(0.5),
								pk.Boolean(false), pk.Boolean(false), pk.VarInt(tb.Ctrl.NextSeq()),
							))
							if cItem == "water_bucket" || cItem == "powder_snow_bucket" {
								_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayUseItem, pk.VarInt(0), pk.VarInt(tb.Ctrl.NextSeq()), pk.Float(curYaw), pk.Float(90.0)))
								clutchScoopPending = true
								clutchScoopAt = now.Add(250 * time.Millisecond)
							}
							msg := fmt.Sprintf("高空坠落触发落地自救 (%s)", cItem)
							a.Log("SYS", "[REFLEX] "+msg)
							tb.RecordReflexEvent(msg)
							return
						}
					}
				}
				// 0b-2. Void / deep-cliff Ender Pearl rescue when there is NO floor within 12 blocks below.
				isVoidDanger := (dim == "the_end" && py < 48) || vy < -0.65
				if isVoidDanger && pearlReady && now.Sub(lastPearlRescueAt) >= 1500*time.Millisecond {
					if _, hasFloor := findFallLandingBlock(w, ix, iy, iz, 12); !hasFloor {
						if pSlot := findHotbarSlotByName(w, "ender_pearl"); pSlot >= 0 {
							if tx, ty, tz, ok := findPearlRescueTarget(w, px, py, pz); ok {
								lastPearlRescueAt = now
								pYaw, pPitch := calcPearlAngles(px, eyeY, pz, tx, ty, tz)
								if pSlot != curSlot {
									_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlaySetCarriedItem, pk.Short(pSlot)))
									w.Mu.Lock()
									w.HeldSlot = pSlot
									w.Mu.Unlock()
								}
								w.Mu.Lock()
								w.Yaw, w.Pitch = pYaw, pPitch
								w.Mu.Unlock()
								_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayMovePlayerRot, pk.Float(pYaw), pk.Float(pPitch), pk.Byte(0)))
								_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayUseItem, pk.VarInt(0), pk.VarInt(tb.Ctrl.NextSeq()), pk.Float(pYaw), pk.Float(pPitch)))
								msg := fmt.Sprintf("坠落深渊/虚空，自动投掷末影珍珠拉回 [%.0f,%.0f,%.0f]", tx, ty, tz)
								a.Log("SYS", "[REFLEX] "+msg)
								tb.RecordReflexEvent(msg)
								return
							}
						}
					}
				}
			}
		}

		// 1. Bat incoming ghast fireball back!
		if nearFireball != nil && now.Sub(lastFireballSwingAt) >= 150*time.Millisecond {
			aimX, aimY, aimZ := nearFireball.X, nearFireball.Y, nearFireball.Z
			if nearestGhast != nil {
				aimX, aimY, aimZ = nearestGhast.X, nearestGhast.Y+2.0, nearestGhast.Z
			}
			dx, dy, dz := aimX-px, aimY-eyeY, aimZ-pz
			horiz := math.Hypot(dx, dz)
			tYaw := float32(-math.Atan2(dx, dz) * 180.0 / math.Pi)
			tPitch := float32(-math.Atan2(dy, horiz) * 180.0 / math.Pi)
			w.Mu.Lock()
			w.Yaw, w.Pitch = tYaw, tPitch
			w.Mu.Unlock()
			_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayAttack, pk.VarInt(nearFireball.ID)))
			lastFireballSwingAt = now
			if now.Sub(lastShieldLogAt) > 2*time.Second {
				msg := fmt.Sprintf("反弹来袭火球 (%.1fm)", bestFBDist)
				a.Log("SYS", "[REFLEX] "+msg)
				tb.RecordReflexEvent(msg)
				lastShieldLogAt = now
			}
			return
		}

		// 2. Raise offhand shield facing incoming moving projectiles OR aiming archers/blazes
		// (never interfere while main hand is busy).
		shieldTarget := nearProj
		shieldDist := bestProjDist
		shieldReason := "来袭"
		if shieldTarget == nil && nearAimer != nil {
			shieldTarget = nearAimer
			shieldDist = bestAimerDist
			shieldReason = "瞄准蓄力"
		}
		if shieldTarget != nil && hasOffhandShield && !usingMainHand {
			dx, dy, dz := shieldTarget.X-px, shieldTarget.Y+1.0-eyeY, shieldTarget.Z-pz
			if shieldTarget == nearProj {
				dy = shieldTarget.Y - eyeY
			}
			horiz := math.Hypot(dx, dz)
			tYaw := float32(-math.Atan2(dx, dz) * 180.0 / math.Pi)
			tPitch := float32(-math.Atan2(dy, horiz) * 180.0 / math.Pi)
			w.Mu.Lock()
			w.Yaw, w.Pitch = tYaw, tPitch
			w.Mu.Unlock()
			if !shieldRaised {
				_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayUseItem, pk.VarInt(1), pk.VarInt(tb.Ctrl.NextSeq()), pk.Float(tYaw), pk.Float(tPitch)))
				w.Mu.Lock()
				w.ReflexShieldUp = true
				w.Mu.Unlock()
				if now.Sub(lastShieldLogAt) > 3*time.Second {
					msg := fmt.Sprintf("检测到 %s %s (%.1fm)，自动转身举盾格挡", shieldTarget.TypeName, shieldReason, shieldDist)
					a.Log("SYS", "[REFLEX] "+msg)
					tb.RecordReflexEvent(msg)
					lastShieldLogAt = now
				}
			}
			shieldUpUntil = now.Add(650 * time.Millisecond)
		} else if shieldRaised && !usingMainHand && now.After(shieldUpUntil) {
			_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayPlayerAction, pk.VarInt(proto.PlayerActionReleaseUseItem), pk.Long(0), pk.Byte(0), pk.VarInt(tb.Ctrl.NextSeq())))
			w.Mu.Lock()
			w.ReflexShieldUp = false
			w.Mu.Unlock()
		}

		// 3. Drive-by melee knockback strike during idle or Goto walk (never hijack held slot during place/drop/interact!).
		activeTool := tb.ActiveToolName()
		canDriveBy := activeTool == "" || activeTool == "go"
		if driveByHostile != nil && canDriveBy && !usingMainHand && !shieldRaised {
			driveByCD := meleeCooldownForItem(heldName)
			if now.Sub(lastDriveByAt) >= driveByCD {
				equipped := equipBestMeleeForReflex(tb)
				if eqCD := meleeCooldownForItem(equipped); eqCD > driveByCD && now.Sub(lastDriveByAt) < eqCD {
					// Switched to a slower weapon (e.g. axe); wait for full charge on next tick.
				} else {
					_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayAttack, pk.VarInt(driveByHostile.ID)))
					_ = tb.Client.WritePacket(pk.Marshal(proto.C2SPlayPunch))
					w.RecordSwing()
					lastDriveByAt = now
				}
			}
		}

		// 4. Escape hollow trap blocks (hopper/composter/cauldron).
		if now.Sub(lastHollowJumpAt) >= 400*time.Millisecond {
			feetBlk := w.GetBlockName(int(math.Floor(px)), int(math.Floor(py)), int(math.Floor(pz)))
			if isHollowTrapBlock(feetBlk) {
				tb.Ctrl.Jump(180 * time.Millisecond)
				lastHollowJumpAt = now
			}
		}

		// 5. Passive Enderman gaze avoidance: gently pitch gaze down if our look vector
		// is about to sweep across an unprovoked enderman's eyes during travel/idle.
		if len(nearbyEndermen) > 0 && !usingMainHand && !shieldRaised && activeTool != "use" {
			if shouldAvoidEndermanGaze(px, eyeY, pz, curYaw, curPitch, nearbyEndermen) {
				w.Mu.Lock()
				w.Pitch = 24.0
				w.Mu.Unlock()
			}
		}
	}
}

func isSuffocatingBlock(name string) bool {
	if name == "" || world.IsAir(name) || world.IsPassable(name) || !world.IsSolid(name) {
		return false
	}
	if p, ok := proto.BlockProps(name); ok {
		return p.FullCube
	}
	return false
}

func findBestDigToolForBlock(w *world.World, blk string) int {
	w.Mu.RLock()
	defer w.Mu.RUnlock()
	bestSlot := -1
	bestMs := world.DigDurationMs(blk, "")
	for i := 0; i < 9; i++ {
		sl := w.Inv[36+i]
		if sl.Count <= 0 || sl.Name == "" {
			continue
		}
		ms := world.DigDurationMs(blk, sl.Name)
		if ms < bestMs {
			bestMs = ms
			bestSlot = i
		}
	}
	return bestSlot
}

// findFallLandingBlock scans 1..maxDepth blocks directly below (ix, iy, iz) for a solid landing block.
// Returns (landingBlockY, true) if solid ground is found without water cushioning above it.
func findFallLandingBlock(w *world.World, ix, iy, iz, maxDepth int) (int, bool) {
	if w == nil || !w.HasChunkAt(ix, iz) {
		return 0, false
	}
	for dy := 1; dy <= maxDepth; dy++ {
		by := iy - dy
		b := w.GetBlockName(ix, by, iz)
		if b == "water" || b == "cobweb" || b == "powder_snow" {
			return 0, false
		}
		if world.IsSolid(b) {
			return by, true
		}
	}
	return 0, false
}

// findClutchHotbarSlot picks the highest-priority fall-clutch item in hotbar (0..8).
func findClutchHotbarSlot(w *world.World, isNether bool) (int, string) {
	order := []string{"water_bucket", "powder_snow_bucket", "slime_block", "cobweb", "hay_block"}
	if isNether {
		order = []string{"powder_snow_bucket", "slime_block", "cobweb", "hay_block"}
	}
	w.Mu.RLock()
	defer w.Mu.RUnlock()
	for _, want := range order {
		for i := 0; i < 9; i++ {
			if w.Inv[36+i].Count > 0 && w.Inv[36+i].Name == want {
				return i, want
			}
		}
	}
	return -1, ""
}

// findPearlRescueTarget finds the nearest safe standable solid ledge within 4..24 blocks
// (at or above py-2) to throw an ender pearl toward when falling into the void/abyss.
func findPearlRescueTarget(w *world.World, px, py, pz float64) (float64, float64, float64, bool) {
	if w == nil {
		return 0, 0, 0, false
	}
	ix, iy, iz := int(math.Floor(px)), int(math.Floor(py)), int(math.Floor(pz))
	bestDist2 := 1e9
	var bx, by, bz float64
	found := false
	for r := 4; r <= 24; r += 2 {
		for deg := 0.0; deg < 360.0; deg += 22.5 {
			ang := deg * math.Pi / 180.0
			tx := ix + int(math.Round(math.Cos(ang)*float64(r)))
			tz := iz + int(math.Round(math.Sin(ang)*float64(r)))
			if !w.HasChunkAt(tx, tz) {
				continue
			}
			for dy := -2; dy <= 12; dy++ {
				ty := iy + dy
				below := w.GetBlockName(tx, ty-1, tz)
				feet := w.GetBlockName(tx, ty, tz)
				head := w.GetBlockName(tx, ty+1, tz)
				if !world.IsSolid(below) || world.IsDamageHazard(below) ||
					!world.IsPassable(feet) || world.IsDamageHazard(feet) || feet == "lava" ||
					!world.IsPassable(head) || head == "lava" {
					continue
				}
				d2 := float64((tx-ix)*(tx-ix) + (ty-iy)*(ty-iy) + (tz-iz)*(tz-iz))
				if d2 < bestDist2 {
					bestDist2 = d2
					bx, by, bz = float64(tx)+0.5, float64(ty)+0.5, float64(tz)+0.5
					found = true
				}
			}
		}
		if found {
			break
		}
	}
	return bx, by, bz, found
}

// calcPearlAngles computes vanilla ender-pearl launch (yaw, pitch) for v0=1.5, g=0.03.
func calcPearlAngles(eyeX, eyeY, eyeZ, tx, ty, tz float64) (float32, float32) {
	dx, dy, dz := tx-eyeX, ty-eyeY, tz-eyeZ
	horiz := math.Hypot(dx, dz)
	yaw := float32(math.Atan2(-dx, dz) * 180.0 / math.Pi)
	if horiz < 0.5 {
		return yaw, -45
	}
	const v, g = 1.5, 0.03
	v2 := v * v
	disc := v2*v2 - g*(g*horiz*horiz+2*dy*v2)
	var angleRad float64
	if disc >= 0 {
		angleRad = math.Atan((v2 - math.Sqrt(disc)) / (g * horiz))
	} else {
		angleRad = math.Pi / 4.0
	}
	pitch := float32(-angleRad * 180.0 / math.Pi)
	if pitch < -85 {
		pitch = -85
	} else if pitch > 85 {
		pitch = 85
	}
	return yaw, pitch
}

// shouldAvoidEndermanGaze reports whether the player's current look vector is pointed
// within ~18 degrees of an unprovoked enderman's eyes (vanilla aggro cone).
func shouldAvoidEndermanGaze(px, eyeY, pz float64, yawDeg, pitchDeg float32, endermen []world.Entity) bool {
	if pitchDeg >= 18.0 || len(endermen) == 0 {
		return false
	}
	yawRad := float64(yawDeg) * math.Pi / 180.0
	pitchRad := float64(pitchDeg) * math.Pi / 180.0
	lx := -math.Sin(yawRad) * math.Cos(pitchRad)
	ly := -math.Sin(pitchRad)
	lz := math.Cos(yawRad) * math.Cos(pitchRad)
	for _, e := range endermen {
		dx, dy, dz := e.X-px, (e.Y+2.55)-eyeY, e.Z-pz
		dist := math.Sqrt(dx*dx + dy*dy + dz*dz)
		if dist < 1.0 || dist > 32.0 {
			continue
		}
		dot := (lx*dx + ly*dy + lz*dz) / dist
		if dot > 0.95 {
			return true
		}
	}
	return false
}

func waterDepthAbove(w *world.World, ix, iy, iz int) int {
	depth := 0
	for dy := 1; dy <= 16; dy++ {
		n := w.GetBlockName(ix, iy+dy, iz)
		if n == "water" || n == "bubble_column" || n == "kelp" || n == "kelp_plant" || n == "seagrass" || n == "tall_seagrass" {
			depth++
		} else {
			break
		}
	}
	return depth
}

func findHotbarSlotByName(w *world.World, name string) int {
	w.Mu.RLock()
	defer w.Mu.RUnlock()
	for i := 0; i < 9; i++ {
		if w.Inv[36+i].Count > 0 && w.Inv[36+i].Name == name {
			return i
		}
	}
	return -1
}

func isRangedAimerType(t string) bool {
	if proto.EntityHasTag(t, proto.EntityTagSkeleton) {
		return true
	}
	switch t {
	case "pillager", "illusioner", "blaze", "piglin", "drowned":
		return true
	default:
		return false
	}
}
