package agent

import (
	"github.com/keakon/chord/internal/agent/requestshape"
	"github.com/keakon/chord/internal/message"
)

// Durable rows, rather than a model's runtime cycle, own the two notice slots.
// A model switch can reuse a still-valid row without appending another card.
// A row the armed withdrawal selects is omitted from requests while its
// durable removal waits for an idle boundary, so it no longer counts as
// present: a re-crossing before that sweep must stage a fresh notice instead
// of leaving one request with neither the omitted row nor a fresh one.
func (a *MainAgent) hasDurablePressureNotice(level string) bool {
	if a == nil || a.ctxMgr == nil {
		return false
	}
	slot := pressureNoticeSlot(level)
	if slot < 0 {
		return false
	}
	withdrawing := a.contextNoticesStale.Load() &&
		pressureSlotWithdrawn(slot, a.contextNoticeWithdrawalScope.Load())
	found := false
	// A read-locked backward scan answers the existence check without the
	// full-history Snapshot deep copy; it stops at the first durable row in
	// the slot.
	a.ctxMgr.ScanBackward(func(msg *message.Message) bool {
		if msg.Kind != message.KindContextNotice || pressureNoticeSlot(msg.NoticeLevel) != slot {
			return false
		}
		if withdrawing {
			return false
		}
		found = true
		return true
	})
	return found
}

// Re-evaluate notices only across a model switch or a changed prefix before
// an existing notice. Changes after a notice cannot invalidate its cache.
// Validity itself is reading-based (pressureNoticeValidity): the prefix only
// decides which slots are re-derived here.
func (a *MainAgent) reconcilePressureNoticesForModel(messages, prepared []message.Message, modelRef string, compactionBudget int) []message.Message {
	if a == nil || a.ctxMgr == nil || modelRef == "" {
		return a.omitStaleContextNoticesFromRequest(messages)
	}
	a.overlayClaims.mu.Lock()
	previous := a.overlayClaims.noticeModel
	previousPrefix := a.overlayClaims.noticePrefixSource
	prefixKnown := a.overlayClaims.noticePrefixesKnown
	a.overlayClaims.mu.Unlock()
	// Only the same-model path consumes the slot scan: it decides both the
	// early return below and which retained rows are force-kept later. A model
	// switch re-derives every level from its own reading, so scanning prefixes
	// there would do work the branch never reads.
	changedSlots := [pressureNoticeSlotCount]bool{}
	tokens := a.contextTokensForModel(modelRef)
	keepPrefix := previous == modelRef && tokens > 0
	if keepPrefix && prefixKnown {
		for _, msg := range prepared {
			slot := pressureNoticeSlot(msg.NoticeLevel)
			if msg.Kind == message.KindContextNotice && slot >= 0 && pressureNoticePrefixChanged(previousPrefix, prepared, slot) {
				changedSlots[slot] = true
			}
		}
	}
	if keepPrefix && !anyChangedSlot(changedSlots) {
		return a.omitStaleContextNoticesFromRequest(messages)
	}
	// The reading justifies the levels the usage crosses; a slot whose own
	// prefix changed is not force-kept by this pass, while an unchanged
	// prefix keeps its row justified without touching the cacheable prefix.
	pressure, compaction := a.pressureNoticeValidity(modelRef, compactionBudget, tokens)
	// The manual dimension is armed-driven, not usage-driven: the notice stays
	// justified while the intent is armed and is withdrawn once it is not.
	manual := a.manualNoticeActive()
	if keepPrefix {
		// A slot whose prefix changed is re-derived from the reading above;
		// an unchanged prefix keeps its row justified without disturbing the
		// cacheable prefix the next request rebuilds on.
		for _, msg := range messages {
			if msg.Kind != message.KindContextNotice {
				continue
			}
			switch pressureNoticeSlot(msg.NoticeLevel) {
			case 0:
				if !changedSlots[0] {
					pressure = true
				}
			case 1:
				if !changedSlots[1] {
					compaction = true
				}
			}
		}
	}
	// Preserve a pending manual text across the pending clear below: the gate
	// staged it for this very request, and the re-evaluation only re-derives
	// the usage-driven levels.
	pendingManual := a.takePendingContextNoticeText(contextNoticeManual)
	a.clearPendingContextNotices()
	a.resetContextNotices()
	if pendingManual != "" {
		a.setPendingContextNoticeText(contextNoticeManual, pendingManual)
	}
	a.setPressureNoticeValidity(pressure, compaction, manual)
	messages = a.omitStaleContextNoticesFromRequest(messages)
	if pressure || compaction {
		key := a.currentOverlayWindowKey()
		key.modelRef = modelRef
		a.notePressureStage(pressureStageReminded, key)
	}
	// The ladder lives inside stageContextNotice: a live higher-priority
	// notice (the armed manual intent, a retained row, a pending text)
	// suppresses the re-queued text while the retained rows keep replaying.
	if pressure {
		a.stageContextNotice(contextNoticePressure, buildContextPressureReminderText())
	}
	if compaction {
		a.stageContextNotice(contextNoticeWarning, compactionThresholdNoticeText)
	}
	return messages
}

// The fallback target can differ from the running model until its first token.
// Its budget must never be paired with the running model's reading.
func (a *MainAgent) contextTokensForModel(modelRef string) int {
	a.llmMu.RLock()
	defer a.llmMu.RUnlock()
	if modelRef == "" || modelRef != a.usageObservationModelRef {
		return 0
	}
	return a.ctxMgr.ObservedContextTokens()
}

func (a *MainAgent) pressureNoticeValidity(modelRef string, compactionBudget, tokens int) (pressure, compaction bool) {
	threshold := a.effectiveCompactionThreshold(modelRef)
	reminder := a.effectiveReminderPctForModelRef(modelRef, threshold)
	usable := max(compactionBudget-a.effectiveCompactionReservedInput(), 0)
	if tokens <= 0 || !a.compactContextVisible() || threshold <= 0 || usable <= 0 {
		return false, false
	}
	usage := float64(tokens) / float64(usable)
	return reminder > 0 && reminder < threshold && usage >= reminder,
		usage >= threshold
}

func anyChangedSlot(slots [pressureNoticeSlotCount]bool) bool {
	for _, changed := range slots {
		if changed {
			return true
		}
	}
	return false
}

// A fallback is still the same in-flight round: filter invalid signals before
// the target sees them, without changing compaction's durable source boundary.
// Missing applicable notices are appended for the target, reusing durable rows
// when available and persisting newly crossed thresholds through the same
// dispatch path as the primary request. The size judgment is usage-only: a
// fallback boundary with no observed or frozen reading justifies no notice.
func (a *MainAgent) reconcileFallbackPressureNotices(messages []message.Message, modelRef string, compactionBudget int) []message.Message {
	if a == nil || a.ctxMgr == nil {
		return messages
	}
	tokens := a.contextTokensForModel(modelRef)
	pressure, compaction := a.pressureNoticeValidity(modelRef, compactionBudget, tokens)
	manual := a.manualNoticeActive()
	a.setPressureNoticeValidity(pressure, compaction, manual)
	var out []message.Message
	var present pressureNoticeRecord
	for i, msg := range messages {
		slot := -1
		if msg.Kind == message.KindContextNotice || msg.Kind == message.KindTurnOverlay {
			slot = pressureNoticeSlot(msg.NoticeLevel)
		}
		if slot == 0 && !pressure || slot == 1 && !compaction || slot == 2 && !manual ||
			msg.Kind == message.KindTurnOverlay && msg.NoticeLevel == contextNoticeStageBoundary && tokens <= 0 {
			if out == nil {
				out = make([]message.Message, 0, len(messages))
				out = append(out, messages[:i]...)
			}
			continue
		}
		if slot >= 0 {
			present[slot] = true
		}
		if out != nil {
			out = append(out, msg)
		}
	}
	if out != nil {
		messages = out
	}
	valid := pressureNoticeRecord{pressure, compaction, manual}
	var durable [pressureNoticeSlotCount]message.Message
	needDurable := false
	for slot, keep := range valid {
		if keep && !present[slot] && slot != pressureNoticeSlot(contextNoticeManual) {
			needDurable = true
			break
		}
	}
	if needDurable {
		a.ctxMgr.ScanBackward(func(row *message.Message) bool {
			if row.Kind != message.KindContextNotice {
				return false
			}
			rowSlot := pressureNoticeSlot(row.NoticeLevel)
			if rowSlot < 0 || durable[rowSlot].Kind != "" {
				return false
			}
			durable[rowSlot] = row.Clone()
			return durable[pressureNoticeSlot(contextNoticePressure)].Kind != "" && durable[pressureNoticeSlot(contextNoticeWarning)].Kind != ""
		})
	}
	var appended bool
	for slot, keep := range valid {
		if !keep || present[slot] {
			continue
		}
		// Manual rows are only ever written by the compaction gate; a fallback
		// must not invent one.
		if slot == pressureNoticeSlot(contextNoticeManual) {
			continue
		}
		// The injection ladder: a live higher-priority notice suppresses
		// appending a lower level — one appended in this same pass, a retained
		// durable row, or the armed manual intent.
		if slot == 0 && (valid[pressureNoticeSlot(contextNoticeWarning)] || a.higherPriorityNoticeActive(contextNoticePressure)) {
			continue
		}
		if slot == 1 && a.higherPriorityNoticeActive(contextNoticeWarning) {
			continue
		}
		notice := durable[slot]
		if notice.Kind == "" {
			level, text := contextNoticePressure, buildContextPressureReminderText()
			if slot == 1 {
				level, text = contextNoticeWarning, compactionThresholdNoticeText
			}
			key := a.currentOverlayWindowKey()
			key.modelRef = modelRef
			a.notePressureStage(pressureStageReminded, key)
			if slot == 0 {
				a.noteContextPressureReminderAttached()
			} else {
				a.noteCompactionWarningAttached()
			}
			a.stashContextNotice(level, text)
			notice = message.Message{Role: message.RoleUser, NoticeLevel: level, Content: message.SystemReminderOverlayText(text)}
			appended = true
		}
		// A model switch permits reselecting notices. Reusing a durable notice
		// at the request tail avoids rebuilding unrelated input.
		notice.Kind = message.KindTurnOverlay
		messages = append(messages, notice)
	}
	if appended {
		a.markOverlayClaimsDelivered()
	}
	return messages
}

// Compare only the surface preceding the selected threshold, ignoring notice
// rows themselves. When the previous request first delivered this threshold,
// its durable row was appended at the prepared history's end.
func pressureNoticePrefixChanged(previous, current []message.Message, slot int) bool {
	prefix := func(messages []message.Message) []message.Message {
		for i, msg := range messages {
			if msg.Kind == message.KindContextNotice && pressureNoticeSlot(msg.NoticeLevel) == slot {
				return messages[:i]
			}
		}
		return messages
	}
	previous, current = prefix(previous), prefix(current)
	i, j := 0, 0
	for {
		for i < len(previous) && previous[i].Kind == message.KindContextNotice {
			i++
		}
		for j < len(current) && current[j].Kind == message.KindContextNotice {
			j++
		}
		if i == len(previous) || j == len(current) {
			return i != len(previous) || j != len(current)
		}
		if !requestshape.MessageEquivalent(&previous[i], &current[j]) {
			return true
		}
		i++
		j++
	}
}

// Only dispatched requests establish a comparison baseline; a cancelled
// preparation must not pretend its reduced prefix reached the provider. Reuse
// the prepared surface when it still matches this request; if another request
// replaced that surface before dispatch confirmation, snapshot the confirmed
// messages directly instead.
func (a *MainAgent) rememberPressureNoticeRequest(messages []message.Message, modelRef string) {
	a.loopReductionMu.Lock()
	var preparedSurface []message.Message
	if len(a.lastPreparedLLMRequestPrefix) == len(messages) &&
		requestshape.MessagesEquivalent(a.lastPreparedLLMRequestPrefix, messages) {
		preparedSurface = a.lastPreparedLLMRequestPrefix
	}
	a.loopReductionMu.Unlock()

	a.overlayClaims.mu.Lock()
	previous := a.overlayClaims.noticePrefixSource
	a.overlayClaims.mu.Unlock()
	source := preparedSurface
	if source == nil {
		source = cowRequestShapeSlice(previous, messages)
	}
	a.overlayClaims.mu.Lock()
	a.overlayClaims.noticeModel = modelRef
	a.overlayClaims.noticePrefixSource = source
	a.overlayClaims.noticePrefixesKnown = true
	a.overlayClaims.mu.Unlock()
}

// Immediate filtering and deferred durable cleanup share the same selection.
// No transcript indices move while an active compaction still references them.
// The manual dimension is armed-driven: its rows stay justified while the
// intent is armed and are withdrawn once it is not.
func (a *MainAgent) setPressureNoticeValidity(pressure, compaction, manual bool) {
	if pressure && compaction && manual {
		a.disarmContextNoticeCleanup()
		return
	}
	scope := contextNoticeWithdrawAll
	if pressure {
		scope &^= contextNoticeWithdrawPressure
	}
	if compaction {
		scope &^= contextNoticeWithdrawCompaction
	}
	if manual {
		scope &^= contextNoticeWithdrawManual
	}
	a.contextNoticeWithdrawalScope.Store(scope)
	a.contextNoticesStale.Store(a.contextNoticesPersisted.Load())
}
