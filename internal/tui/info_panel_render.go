package tui

import (
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/keakon/lipgloss/v2"

	"github.com/keakon/chord/internal/agent"
)

// infoPanelFingerprint builds a cheap key over the data used to build the
// unscrolled info panel content. The scroll offset is applied separately.
// payloadStats is the render pass's single focused-context snapshot, shared
// with the usage block so a parked transcript is not loaded twice per render.
func (m *Model) infoPanelFingerprint(width, height int, integrations infoPanelIntegrations, payloadStats agent.ContextPayloadStats) string {
	var b strings.Builder
	var number [64]byte
	appendInt := func(v int) {
		b.Write(strconv.AppendInt(number[:0], int64(v), 10))
	}
	appendInt64 := func(v int64) {
		b.Write(strconv.AppendInt(number[:0], v, 10))
	}
	appendUint64 := func(v uint64) {
		b.Write(strconv.AppendUint(number[:0], v, 10))
	}
	appendFloat6 := func(v float64) {
		b.Write(strconv.AppendFloat(number[:0], v, 'f', 6, 64))
	}
	appendBool := func(v bool) {
		if v {
			b.WriteByte('1')
		} else {
			b.WriteByte('0')
		}
	}
	appendSep := func() {
		b.WriteByte('|')
	}

	b.Grow(256)
	appendInt(width)
	appendSep()
	appendInt(height)
	appendSep()
	appendBool(m.mode == ModeStatus)
	appendSep()

	// Model identity and provider data share the render pass's snapshot.
	modelState := m.focusedModelState()
	keysConfirmed, keysTotal := modelState.KeysConfirmed, modelState.KeysTotal
	b.WriteString(modelState.Backend)
	appendSep()
	b.WriteString(modelState.DisplayRef)
	appendSep()
	b.WriteString(modelState.RunningRef)
	appendSep()
	b.WriteString(string(modelState.ServiceTier))
	appendSep()
	b.WriteString(string(modelState.EffectiveTier))
	appendSep()
	appendBool(m.isFocusedAgentBusy())
	appendSep()
	b.WriteString(modelState.PoolName)
	appendSep()
	for _, pool := range modelState.PoolNames {
		b.WriteString(pool)
		appendSep()
	}
	poolTarget := m.focusedModelPoolTarget()
	pendingPool := m.pendingPoolSwitchForTarget(poolTarget)
	b.WriteString(modelPoolSwitchKey(poolTarget))
	appendSep()
	b.WriteString(pendingPool.from)
	appendSep()
	b.WriteString(pendingPool.to)
	appendSep()
	appendUint64(pendingPool.generation)
	appendBool(pendingPool.show)
	appendBool(pendingPool.requiresBusy)
	appendSep()
	appendInt(keysConfirmed)
	appendSep()
	appendInt(keysTotal)
	appendSep()

	// Rate limit snapshot (1-second bucket for countdown display)
	snap := modelState.RateLimit
	if snap != nil {
		ts := time.Now().Unix() // 1-second granularity matches displayed precision
		if snap.Primary != nil {
			b.WriteByte('P')
			appendFloat6(snap.Primary.UsedPercent())
			appendSep()
			appendInt64(snap.Primary.WindowMinutes)
			appendSep()
			appendInt64(snap.Primary.ResetsAt.Unix())
			appendSep()
			appendInt64(ts)
			appendSep()
		}
		if snap.Secondary != nil {
			b.WriteByte('S')
			appendFloat6(snap.Secondary.UsedPercent())
			appendSep()
			appendInt64(snap.Secondary.WindowMinutes)
			appendSep()
			appendInt64(snap.Secondary.ResetsAt.Unix())
			appendSep()
			appendInt64(ts)
			appendSep()
		}
	}

	// Context / token / cost
	cur, limit := m.agent.GetContextStats()
	usageState := m.agent.GetContextUsageState()
	reminder, threshold := m.contextPressureLinesForFocusedModel()
	contextBytes := payloadStats.Bytes
	msgCount := payloadStats.Messages
	reduction := m.agent.GetContextReductionStats()
	stats := m.agent.GetSidebarUsageStats()
	appendInt(cur)
	appendSep()
	appendInt(limit)
	appendSep()
	b.WriteString(string(usageState))
	appendSep()
	appendFloat6(reminder)
	appendSep()
	appendFloat6(threshold)
	appendSep()
	appendInt(contextBytes)
	appendSep()
	appendInt(msgCount)
	appendSep()
	appendInt(reduction.Messages)
	appendSep()
	appendInt(reduction.Bytes)
	appendSep()
	appendInt(reduction.CurrentBytes)
	appendSep()
	appendInt(reduction.CurrentMessages)
	appendSep()
	appendBool(reduction.Protected)
	appendSep()
	appendBool(reduction.ReusedStable)
	appendSep()
	appendInt64(stats.InputTokens)
	appendSep()
	appendInt64(stats.OutputTokens)
	appendSep()
	appendInt64(stats.CacheReadTokens)
	appendSep()
	appendInt64(stats.CacheWriteTokens)
	appendSep()
	appendFloat6(stats.EstimatedCost)
	appendSep()
	if speed := stats.ByModel[modelState.DisplayRef]; speed != nil {
		appendInt64(speed.ThroughputTokens)
		appendSep()
		appendInt64(speed.GenerationNs)
		appendSep()
		appendInt64(speed.ThroughputSamples)
		appendSep()
		appendInt64(speed.FirstOutputTotalNs)
		appendSep()
		appendInt64(speed.FirstOutputSamples)
	}
	appendSep()

	// Wall-clock TIME section buckets
	walltime := m.agent.GetSidebarWalltimeStats()
	appendInt64(int64(walltime.Model))
	appendSep()
	appendInt64(int64(walltime.Tool))
	appendSep()
	appendInt64(int64(walltime.Cooldown))
	appendSep()
	appendInt64(int64(walltime.UserWait))
	appendSep()
	appendInt64(int64(walltime.Compaction))
	appendSep()

	// LSP rows
	for _, r := range integrations.lsp {
		b.WriteByte('L')
		b.WriteString(r.Name)
		appendSep()
		appendBool(r.OK)
		appendBool(r.Pending)
		appendBool(r.Idle)
		appendInt(r.Errors)
		appendInt(r.Warnings)
		b.WriteString(r.Err)
		appendSep()
	}
	appendBool(m.infoPanelSectionCollapsed(infoPanelSectionLSP, integrations.collapsed(infoPanelSectionLSP)))
	appendSep()
	// MCP rows
	for _, r := range integrations.mcp {
		b.WriteByte('M')
		b.WriteString(r.Name)
		appendBool(r.OK)
		appendBool(r.Pending)
		appendBool(r.Idle)
		appendBool(r.Disabled)
		appendBool(r.Retrying)
		appendInt(r.Attempt)
		appendInt(r.MaxAttempts)
		b.WriteString(r.Err)
		appendSep()
	}
	appendBool(m.infoPanelSectionCollapsed(infoPanelSectionMCP, integrations.collapsed(infoPanelSectionMCP)))
	appendSep()

	// Git status
	gitInfo := m.gitStatus.Info
	appendBool(gitInfo.Present)
	b.WriteString(gitInfo.Branch)
	appendSep()
	b.WriteString(gitInfo.Commit)
	appendSep()
	b.WriteString(gitInfo.WorktreeName)
	appendSep()
	appendInt(gitInfo.ChangedFiles)
	appendSep()
	appendInt(gitInfo.StagedFiles)
	appendSep()
	appendInt(gitInfo.ConflictedFiles)
	appendSep()
	appendInt(gitInfo.Stashes)
	appendSep()
	appendInt(gitInfo.Ahead)
	appendSep()
	appendInt(gitInfo.Behind)
	appendSep()
	appendBool(m.isInfoPanelSectionCollapsed(infoPanelSectionGit))
	appendSep()

	// TODOs
	for _, t := range m.agent.GetTodos() {
		b.WriteByte('T')
		b.WriteString(t.Status)
		b.WriteString(t.Content)
		appendSep()
	}
	appendBool(m.isInfoPanelSectionCollapsed(infoPanelSectionTodos))
	appendSep()

	// Invoked skills
	for _, sk := range integrations.skills {
		if sk == nil {
			continue
		}
		b.WriteByte('K')
		b.WriteString(sk.Name)
		appendBool(sk.Invoked)
		appendBool(sk.DisableModelInvocation)
		appendSep()
	}
	for _, sk := range integrations.invoked {
		if sk == nil {
			continue
		}
		b.WriteByte('S')
		b.WriteString(sk.Name)
		appendSep()
	}
	appendBool(m.infoPanelSectionCollapsed(infoPanelSectionSkills, integrations.collapsed(infoPanelSectionSkills)))
	appendSep()

	// Invocation state controls the row icons independently of the catalog.
	for _, state := range integrations.states {
		if state.Meta == nil {
			continue
		}
		b.WriteByte('I')
		b.WriteString(state.Meta.Name)
		appendSep()
		appendBool(state.BodyPresent)
		appendBool(state.LoadedEarlier)
		appendBool(state.PathActivated)
		appendBool(state.NoticeRecorded)
		appendBool(state.ModelCallable)
		appendBool(state.UserLoadable)
		appendSep()
	}

	// Changed files
	appendUint64(m.sidebar.fileEditRevision())
	appendSep()
	appendBool(m.isInfoPanelSectionCollapsed(infoPanelSectionFiles))
	appendSep()

	// Agents sidebar (use raw entry data, not rendered lines)
	b.WriteString(m.focusedAgentIDOrMain())
	appendSep()
	for _, e := range m.sidebar.Agents() {
		b.WriteByte('A')
		b.WriteString(e.ID)
		b.WriteString(e.AgentDefName)
		b.WriteString(e.TaskDesc)
		b.WriteString(e.Status)
		appendBool(e.CompletedBeforeClarificationCancel)
		b.WriteString(e.Color)
		b.WriteString(e.SelectedRef)
		b.WriteString(e.RunningRef)
		b.WriteString(e.LastSummary)
		appendInt(e.UrgentCount)
		b.WriteString(e.LastArtifact.RelPath)
		b.WriteString(e.LastArtifact.Type)
		appendSep()
	}
	appendBool(m.isInfoPanelSectionCollapsed(infoPanelSectionAgents))
	appendSep()

	// Running/stopping background jobs. The exact elapsed value stays out of the
	// key (elapsed is computed at render time from StartedAt), but expanded rows
	// that actually display it are bucketed by second: the panel rebuilds once
	// per second while a job is visible so its elapsed advances, and not at all
	// when there is nothing to show or the section is collapsed.
	jobs := m.activeJobs()
	for _, job := range jobs {
		b.WriteByte('J')
		b.WriteString(job.ID)
		b.WriteString(job.Status)
		b.WriteString(job.AgentID)
		b.WriteString(job.Description)
		b.WriteString(job.Command)
		appendInt64(job.StartedAt.UnixNano())
		appendSep()
	}
	jobsCollapsed := m.isInfoPanelSectionCollapsed(infoPanelSectionJobs)
	appendBool(jobsCollapsed)
	appendSep()
	if len(jobs) > 0 && !jobsCollapsed {
		appendInt64(time.Now().Unix())
		appendSep()
	}

	return b.String()
}

func (m *Model) renderInfoPanel(width int, height int) string {
	if m.beginModelDisplayFrame() {
		defer m.endModelDisplayFrame()
	}
	if width <= 0 {
		return ""
	}

	// Fingerprint-based cache: skip rebuilding when inputs are unchanged.
	// Scrolling invalidates only cachedInfoPanelOut, preserving the complete
	// rendered content for a cheap viewport slice below.
	integrations := m.captureInfoPanelIntegrations()
	// One focused-context snapshot feeds both the fingerprint and the usage
	// block; a parked or settled transcript must not be loaded once per getter.
	payloadStats := m.agent.GetContextPayloadStats()
	fp := m.infoPanelFingerprint(width, 0, integrations, payloadStats)
	contentCached := fp == m.cachedInfoPanelFP &&
		m.cachedInfoPanelW == width
	if contentCached && m.cachedInfoPanelOutValid && m.cachedInfoPanelH == height {
		return m.cachedInfoPanelOut
	}
	if !contentCached {
		m.cachedInfoPanelFP = fp
		m.cachedInfoPanelW = width
		m.cachedInfoPanelH = 0
		m.cachedInfoPanelOutValid = false

		lineW := width - 2
		sep := "\n" + currentStyles.InfoPanelLineBg.Width(lineW).Render("") + "\n"
		m.beginInfoPanelRenderPass()
		blockParts := make([]string, 0, 8)
		appendBlock := func(section infoPanelSectionID, block string) {
			if block == "" {
				return
			}
			if len(blockParts) > 0 {
				blockParts = append(blockParts, sep)
			}
			blockParts = append(blockParts, block)
			m.recordInfoPanelSectionHitBox(section, block)
		}

		stats := m.agent.GetSidebarUsageStats()
		appendBlock("", m.buildInfoPanelBackendBlock(lineW))
		modelBlock, poolRow := m.buildInfoPanelModelBlockWithPoolRow(lineW, stats)
		modelBaseY := m.infoPanelRenderCursorY
		appendBlock("", modelBlock)
		if poolRow >= 0 {
			m.recordInfoPanelClickAction(infoPanelClickOpenModelPool, modelBaseY+poolRow)
		}
		if snap := m.focusedModelState().RateLimit; snap != nil {
			appendBlock("", m.renderRateLimitBlock(snap, lineW))
		}
		usageBlock, tokenRows := m.buildInfoPanelUsageBlockWithTokenRows(width, lineW, stats, payloadStats)
		usageBaseY := m.infoPanelRenderCursorY
		appendBlock("", usageBlock)
		for _, row := range tokenRows {
			m.recordInfoPanelClickAction(infoPanelClickOpenUsageStats, usageBaseY+row)
		}
		appendBlock("", m.buildInfoPanelTimeBlock(lineW))
		appendBlock(infoPanelSectionLSP, m.buildInfoPanelLSPBlock(lineW, integrations))
		appendBlock(infoPanelSectionMCP, m.buildInfoPanelMCPBlock(lineW, integrations))
		skillsBlock, skillRows := m.buildInfoPanelSkillsBlock(lineW, integrations)
		skillsBaseY := m.infoPanelRenderCursorY
		appendBlock(infoPanelSectionSkills, skillsBlock)
		for _, row := range skillRows {
			m.recordInfoPanelClickAction(infoPanelClickOpenSkill, skillsBaseY+row.y, row.name)
		}
		appendBlock(infoPanelSectionGit, m.buildInfoPanelGitBlock(lineW))
		fileBaseY := m.infoPanelRenderCursorY
		appendBlock(infoPanelSectionFiles, m.buildInfoPanelFilesBlock(lineW))
		if !m.isInfoPanelSectionCollapsed(infoPanelSectionFiles) {
			files := m.sidebar.CurrentAgentFiles()
			for i := len(files) - 1; i >= max(0, len(files)-infoPanelEditedFilesHardLimit); i-- {
				if filepath.IsAbs(files[i].Path) {
					row := fileBaseY + 1 + (len(files) - 1 - i)
					m.infoPanelHitBoxes = append(m.infoPanelHitBoxes, infoPanelSectionHitBox{filePath: files[i].Path, startY: row, endY: row + 1})
				}
			}
		}
		// Transient sections render after every stable one: workflows, agents,
		// jobs and todos come and go during a session, and inserting them above would
		// shift the sections a user is reading or clicking.
		if m.mode == ModeStatus {
			appendBlock(infoPanelSectionWorkflows, m.buildInfoPanelWorkflowsBlock(lineW))
		} else if n := m.workflowProgress.needsResume; n > 0 {
			text := "Workflow · resume needed: " + strconv.Itoa(n) + " · " + statusCommand
			appendBlock("", currentStyles.InfoPanelTitle.Width(lineW).Render(text))
		}
		if agentBlock, agentRows := m.buildInfoPanelAgentListBlockWithHits(lineW); agentBlock != "" {
			baseY := m.infoPanelRenderCursorY
			appendBlock(infoPanelSectionAgents, agentBlock)
			for _, hit := range agentRows {
				m.recordInfoPanelAgentHitBox(hit.agentID, baseY+hit.startLine, baseY+hit.endLine)
			}
		}
		if jobsBlock, jobRows := m.buildInfoPanelJobsBlock(lineW); jobsBlock != "" {
			baseY := m.infoPanelRenderCursorY
			appendBlock(infoPanelSectionJobs, jobsBlock)
			for _, hit := range jobRows {
				m.recordInfoPanelJobHitBox(hit.jobID, baseY+hit.startLine, baseY+hit.endLine, hit.stopZoneStartX, hit.stopZoneEndX)
			}
		}
		appendBlock(infoPanelSectionTodos, m.buildInfoPanelTodoBlock(lineW))

		var content string
		switch len(blockParts) {
		case 0:
			content = ""
		case 1:
			content = blockParts[0]
		default:
			var sb strings.Builder
			total := 0
			for _, part := range blockParts {
				total += len(part)
			}
			sb.Grow(total)
			for _, part := range blockParts {
				sb.WriteString(part)
			}
			content = sb.String()
		}
		m.cachedInfoPanelLines = strings.Split(content, "\n")
		m.cachedInfoPanelContentHeight = lipgloss.Height(content)
	}

	finalContent := m.clampAndSliceInfoPanelContent(m.cachedInfoPanelLines, height)
	out := currentStyles.InfoPanelStyle.
		Width(width).
		Height(height).
		Render(finalContent)
	m.cachedInfoPanelH = height
	m.cachedInfoPanelOut = out
	m.cachedInfoPanelOutValid = true
	return out
}

func (m *Model) clampAndSliceInfoPanelContent(lines []string, height int) string {
	m.infoPanelContentHeight = m.cachedInfoPanelContentHeight
	m.infoPanelViewportHeight = height
	maxOffset := m.infoPanelContentHeight - height
	if maxOffset <= 0 {
		m.infoPanelScrollOffset = 0
		return strings.Join(m.highlightStatusSection(lines, 0), "\n")
	}
	if m.infoPanelScrollOffset < 0 {
		m.infoPanelScrollOffset = 0
	} else if m.infoPanelScrollOffset > maxOffset {
		m.infoPanelScrollOffset = maxOffset
	}
	start := m.infoPanelScrollOffset
	if start >= len(lines) {
		return ""
	}
	end := min(start+height, len(lines))
	return strings.Join(m.highlightStatusSection(lines[start:end], start), "\n")
}

func (m *Model) clearInfoPanelRenderCache() {
	m.cachedInfoPanelW = 0
	m.cachedInfoPanelH = 0
	m.cachedInfoPanelFP = ""
	m.cachedInfoPanelLines = nil
	m.cachedInfoPanelContentHeight = 0
	m.cachedInfoPanelOut = ""
	m.cachedInfoPanelOutValid = false
}

func (m *Model) clearInfoPanelViewportCache() {
	m.cachedInfoPanelOut = ""
	m.cachedInfoPanelOutValid = false
}

func (m *Model) scrollInfoPanel(delta int) bool {
	if delta == 0 || m.infoPanelViewportHeight <= 0 || m.infoPanelContentHeight <= m.infoPanelViewportHeight {
		return false
	}
	maxOffset := m.infoPanelContentHeight - m.infoPanelViewportHeight
	next := m.infoPanelScrollOffset + delta
	if next < 0 {
		next = 0
	} else if next > maxOffset {
		next = maxOffset
	}
	if next != m.infoPanelScrollOffset {
		m.infoPanelScrollOffset = next
		m.clearInfoPanelViewportCache()
	}
	return true
}
