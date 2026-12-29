package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
)

const (
	defaultCollectionInterval  = 5 * time.Minute
	maxFinalCollectionAttempts = 3
	maxObservedRolloverDays    = 3
	collectorStateScope        = "plugin"
	collectorStateID           = "collector"
	collectorStateKey          = "checkpoint"
)

type collectorCheckpoint struct {
	ActivationAt string                      `json:"activation_at,omitempty"`
	LastDate     string                      `json:"last_date,omitempty"`
	LastScanAt   string                      `json:"last_scan_at,omitempty"`
	Initialized  bool                        `json:"initialized"`
	Pending      map[string]collectorPending `json:"pending,omitempty"`
}

var errCollectorDisabled = errors.New("collector disabled")

type collectorPending struct {
	ActiveDate     string   `json:"active_date,omitempty"`
	RolloverDates  []string `json:"rollover_dates,omitempty"`
	SubjectBinding string   `json:"subject_binding,omitempty"`
	TaskID         string   `json:"task_id"`
	WorkspaceID    string   `json:"workspace_id"`
	// The current Host target supplies this value; checkpoints retain only its binding.
	ACPSessionID      string         `json:"-"`
	State             string         `json:"state"`
	UpdatedAt         string         `json:"updated_at,omitempty"`
	Attempts          int            `json:"attempts,omitempty"`
	Dates             []string       `json:"dates,omitempty"`
	DateAttempts      map[string]int `json:"date_attempts,omitempty"`
	SourceFingerprint string         `json:"source_fingerprint,omitempty"`
	// Skipped marks a live session the Host currently reports as ineligible.
	// The entry stays queued for a later pass instead of blocking the others.
	Skipped bool `json:"skipped,omitempty"`
}

// collectionSetting separates a failed Host config read from a real value.
// Import must keep retrying a transient read instead of stopping. An unset
// setting uses the default (enabled, per manifest.yaml); a non-boolean
// value is treated as disabled.
func (p *plugin) collectionSetting(ctx context.Context) (bool, bool) {
	host := p.Host()
	if host == nil {
		return false, false
	}
	cfg, err := host.GetConfig(ctx)
	if err != nil {
		log.Printf("reading plugin config: %v", err)
		return false, false
	}
	raw, present := cfg[configKeyCollect]
	if !present {
		return true, true
	}
	value, ok := raw.(bool)
	if !ok {
		return false, true
	}
	return value, true
}

func (p *plugin) collectionEnabled(ctx context.Context) bool {
	enabled, known := p.collectionSetting(ctx)
	return known && enabled
}

// awaitImportCollection waits through a transient config read failure. It
// returns ok=false only when the worker context ended.
func (p *plugin) awaitImportCollection(ctx context.Context) (enabled, ok bool) {
	for {
		value, known := p.collectionSetting(ctx)
		if known {
			return value, true
		}
		if !p.waitImportBudget(ctx, 0) {
			return false, false
		}
	}
}

func (p *plugin) collectionInterval(ctx context.Context) time.Duration {
	value := p.config(ctx)[configKeyInterval]
	minutes := 5.0
	switch typed := value.(type) {
	case float64:
		minutes = typed
	case int:
		minutes = float64(typed)
	case int64:
		minutes = float64(typed)
	}
	if minutes < 1 {
		minutes = 1
	}
	if minutes > 24*60 {
		minutes = 24 * 60
	}
	return time.Duration(minutes * float64(time.Minute))
}

func (p *plugin) startCollector() {
	ctx, cancelConfig := context.WithTimeout(context.Background(), p.hostRead)
	defer cancelConfig()
	if !p.collectionEnabled(ctx) {
		return
	}
	p.collectorMu.Lock()
	defer p.collectorMu.Unlock()
	if p.collectorStarted {
		return
	}
	activationReady := true
	if err := p.recordCollectorActivation(ctx); err != nil {
		activationReady = false
		log.Printf("session-cost collection activation: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.collectorStarted = true
	p.collectorCancel = cancel
	go p.collectorLoop(ctx, p.collectionInterval(context.Background()), activationReady)
}

func (p *plugin) collectorLoop(ctx context.Context, interval time.Duration, activationReady bool) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	wasEnabled := activationReady
	for {
		select {
		case <-ticker.C:
			enabled, known := p.collectionSetting(ctx)
			if !known || !enabled {
				wasEnabled = false
				continue
			}
			if !wasEnabled {
				activationCtx, cancel := context.WithTimeout(ctx, p.hostRead)
				if err := p.recordCollectorActivation(activationCtx); err != nil {
					log.Printf("session-cost collection activation: %v", err)
					cancel()
					continue
				}
				cancel()
				wasEnabled = true
			}
			collected, err := p.collectOnceWithStatus(ctx)
			if !collected {
				wasEnabled = false
				continue
			}
			if err != nil && ctx.Err() == nil {
				log.Printf("session-cost collection: %v", err)
			}
			if !p.scheduleDueReconciliations(ctx) {
				wasEnabled = false
			}
		case <-ctx.Done():
			return
		}
	}
}

func (p *plugin) collectOnce(ctx context.Context) error {
	if !p.collectionEnabled(ctx) {
		return nil
	}
	err := p.collectEnabledOnce(ctx)
	if errors.Is(err, errCollectorDisabled) {
		return nil
	}
	return err
}

func (p *plugin) collectOnceWithStatus(ctx context.Context) (bool, error) {
	if !p.collectionEnabled(ctx) {
		return false, nil
	}
	err := p.collectEnabledOnce(ctx)
	if errors.Is(err, errCollectorDisabled) {
		return false, nil
	}
	return true, err
}

func (p *plugin) collectEnabledOnce(ctx context.Context) error {
	host := p.Host()
	if host == nil {
		return nil
	}
	checkpoint, err := p.loadCollectorCheckpoint(ctx, host)
	if err != nil {
		return err
	}
	previousScan := checkpoint.LastScanAt
	wasInitialized := checkpoint.Initialized
	now := p.now().UTC()
	terminalSince := checkpoint.ActivationAt
	if wasInitialized && (terminalSince == "" || previousScan > terminalSince) {
		terminalSince = previousScan
	}
	sessions, err := listCollectorSessions(ctx, host.Sessions(), previousScan, terminalSince, wasInitialized, checkpoint.Pending)
	if err != nil {
		return err
	}
	if checkpoint.Pending == nil {
		checkpoint.Pending = make(map[string]collectorPending)
	}
	liveIDs := make(map[string]bool)
	for _, session := range sessions {
		liveIDs[session.ID] = true
	}
	deletedIDs := make(map[string]bool)
	for id, pending := range checkpoint.Pending {
		if liveIDs[id] {
			continue
		}
		if pending.SubjectBinding == "" {
			// A binding-less entry can never be collected once its session is
			// gone; keeping it would grow the checkpoint forever.
			delete(checkpoint.Pending, id)
			continue
		}
		state := pending.State
		if isActiveState(state) {
			state = "COMPLETED"
		}
		deletedIDs[id] = true
		sessions = append(sessions, pluginsdk.Session{ID: id, TaskID: pending.TaskID, State: state, UpdatedAt: pending.UpdatedAt})
	}
	eligible := make([]pluginsdk.Session, 0, len(sessions))
	targetsBySession := make(map[string]pluginsdk.UsageCollectionTargetV1)
	for _, session := range sessions {
		if session.ACPSessionID == "" && !deletedIDs[session.ID] {
			continue
		}
		pending, hasPending := checkpoint.Pending[session.ID]
		stateChanged := hasPending && (pending.State != session.State || pending.UpdatedAt != session.UpdatedAt)
		if isTerminalState(session.State) {
			if !hasPending && !sessionEndedAfter(session, terminalSince) {
				continue
			}
			if stateChanged {
				pending.Attempts = 0
			}
		} else if !isActiveState(session.State) {
			continue
		}
		pending.TaskID = session.TaskID
		pending.ACPSessionID = session.ACPSessionID
		pending.State = session.State
		pending.UpdatedAt = session.UpdatedAt
		if isActiveState(session.State) {
			currentDate := collectionDate(now)
			if pending.ActiveDate != "" && pending.ActiveDate != currentDate {
				addObservedRollover(&pending, pending.ActiveDate)
			}
			pending.ActiveDate = currentDate
			pending.Dates = append([]string{currentDate}, pending.RolloverDates...)
		} else if !hasPending || stateChanged {
			if pending.ActiveDate != "" {
				addObservedRollover(&pending, pending.ActiveDate)
				pending.ActiveDate = ""
			}
			pending.Dates = collectorSessionDates(session, now)
			for _, date := range pending.RolloverDates {
				if !containsDate(pending.Dates, date) {
					pending.Dates = append(pending.Dates, date)
				}
			}
		}
		if pending.WorkspaceID == "" {
			task, taskErr := host.Tasks().Get(ctx, session.TaskID)
			if taskErr != nil {
				if usageScopeDenied(taskErr) {
					pending.Skipped = true
					if isTerminalState(session.State) {
						delete(checkpoint.Pending, session.ID)
						continue
					}
					checkpoint.Pending[session.ID] = pending
					continue
				}
				return taskErr
			}
			if task == nil {
				pending.Skipped = true
				if isTerminalState(session.State) {
					delete(checkpoint.Pending, session.ID)
					continue
				}
				checkpoint.Pending[session.ID] = pending
				continue
			}
			pending.WorkspaceID = task.WorkspaceID
		}
		var target pluginsdk.UsageCollectionTargetV1
		var targetErr error
		if deletedIDs[session.ID] {
			target, targetErr = p.resolveCurrentUsageTargetByBinding(ctx, pending.WorkspaceID, session.TaskID, session.ID, pending.SubjectBinding)
		} else {
			target, targetErr = p.currentSourceTarget(ctx, pending.WorkspaceID, session.TaskID, session.ID, session.ACPSessionID, pending.SubjectBinding)
		}
		if targetErr != nil {
			if !usageSourceIneligible(targetErr) {
				return targetErr
			}
			pending.Skipped = true
			if isTerminalState(session.State) {
				delete(checkpoint.Pending, session.ID)
				continue
			}
			checkpoint.Pending[session.ID] = pending
			continue
		}
		if pending.SubjectBinding == "" {
			pending.SubjectBinding = target.SubjectBinding
		}
		pending.Skipped = false
		checkpoint.Pending[session.ID] = pending
		eligible = append(eligible, session)
		targetsBySession[session.ID] = target
	}
	checkpoint.LastScanAt = now.Format(time.RFC3339Nano)
	checkpoint.Initialized = true
	if len(eligible) == 0 {
		return p.saveCollectorCheckpoint(ctx, host, checkpoint)
	}
	// Save the scan boundary and pending terminal work before starting an
	// external command. A timeout or process restart must not turn this scan
	// into an invisible gap in final collection.
	if err := p.saveCollectorCheckpoint(ctx, host, checkpoint); err != nil {
		return err
	}
	sessionsByWorkspace := make(map[string][]pluginsdk.Session)
	for _, session := range eligible {
		pending := checkpoint.Pending[session.ID]
		sessionsByWorkspace[pending.WorkspaceID] = append(sessionsByWorkspace[pending.WorkspaceID], session)
	}
	workspaces := make([]string, 0, len(sessionsByWorkspace))
	for workspaceID := range sessionsByWorkspace {
		workspaces = append(workspaces, workspaceID)
	}
	sort.Strings(workspaces)
	cursorSynced := false
	for _, workspaceID := range workspaces {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !p.collectionEnabled(ctx) {
			return errCollectorDisabled
		}
		coverageOverrides := make(map[string][]pluginsdk.UsageOwnershipDayRangeV1)
		admittedBindings := make(map[string]struct{}, len(sessionsByWorkspace[workspaceID]))
		clients := make(map[string]string, len(sessionsByWorkspace[workspaceID]))
		for _, session := range sessionsByWorkspace[workspaceID] {
			target := targetsBySession[session.ID]
			client := registryClient(target)
			if client == "" && session.AgentDisplayName != "" && session.ACPSessionID == stringValue(target.ExternalSessionID) {
				client = sessionClient(session)
			}
			if client != "" {
				clients[sourceOwnershipTargetKey(target)] = client
			}
			binding := reconciliationBindingHash(target)
			admittedBindings[target.SubjectBinding] = struct{}{}
			pending := checkpoint.Pending[session.ID]
			for _, date := range pending.Dates {
				if date == "" {
					continue
				}
				zone := sourceTimezone()
				if zone == "" {
					return errors.New("cannot resolve source timezone for collector coverage")
				}
				coverageOverrides[binding] = append(coverageOverrides[binding], pluginsdk.UsageOwnershipDayRangeV1{
					StartDay: date, EndDay: date, SourceTimezone: zone,
				})
			}
		}
		if !cursorSynced && slices.Contains(slices.Collect(maps.Values(clients)), cursorClient) {
			p.waitCursorSync(ctx)
			cursorSynced = true
		}
		stream, err := p.collectOwnershipUsageOnSnapshotWithReconstruction(ctx, workspaceID, nil, nil, admittedBindings,
			usageCoverage{}, coverageOverrides, false, reportPriorityCollector, reportTimeout, &sourceOwnershipReconstruction{Clients: clients})
		if err != nil {
			if errors.Is(err, errUsageCollectionDisabled) || (errors.Is(err, errUsageOwnershipAuthorizationChanged) && !p.collectionEnabled(ctx)) {
				return errCollectorDisabled
			}
			return err
		}
		for _, session := range sessionsByWorkspace[workspaceID] {
			pending := checkpoint.Pending[session.ID]
			target := targetsBySession[session.ID]
			result, found := stream.Targets[sourceOwnershipTargetKey(target)]
			if !found {
				return errors.New("usage ownership result omitted a collector target")
			}
			if result.Status == sourceTargetReady {
				pending.Skipped = false
				if result.Fingerprint != "" {
					pending.SourceFingerprint = sourceFingerprintHash(result.Fingerprint)
				}
				for _, date := range append([]string(nil), pending.Dates...) {
					if err := p.recordCollectedUsageDate(ctx, workspaceID, target, date, result.Fingerprint); err != nil {
						return err
					}
					if isActiveState(session.State) && date == pending.ActiveDate {
						pending.Dates = removeDate(pending.Dates, date)
						delete(pending.DateAttempts, date)
					} else {
						finishObservedDate(&pending, date)
					}
				}
				if isTerminalState(session.State) {
					pending.Attempts++
				}
			} else {
				pending.Skipped = result.Status != sourceTargetMissing
				if isTerminalState(session.State) {
					pending.Attempts++
					if pending.Attempts >= maxFinalCollectionAttempts {
						for _, date := range pending.Dates {
							if err := p.recordCollectionResult(ctx, workspaceID, target, date, "", false); err != nil {
								return err
							}
						}
						pending.Dates = nil
					}
				}
			}
			checkpoint.Pending[session.ID] = pending
			if isTerminalState(session.State) && pending.Attempts >= maxFinalCollectionAttempts && len(pending.Dates) == 0 {
				delete(checkpoint.Pending, session.ID)
			}
		}
		if err := p.saveCollectorCheckpoint(ctx, host, checkpoint); err != nil {
			return err
		}
		if err := p.completePendingOwnershipSeal(ctx, workspaceID, stream); err != nil {
			return err
		}
		for _, session := range sessionsByWorkspace[workspaceID] {
			target := targetsBySession[session.ID]
			key := sourceOwnershipTargetKey(target)
			if client := clients[key]; client != "" && stream.Targets[key].Status == sourceTargetReady {
				p.recordRefresh(ownershipRefreshScope(workspaceID, target, client), sourceTargetReady, nil)
			}
		}
	}
	return p.saveCollectorCheckpoint(ctx, host, checkpoint)
}

func sessionEndedAfter(session pluginsdk.Session, timestamp string) bool {
	if session.EndedAt == nil || *session.EndedAt == "" || timestamp == "" {
		return false
	}
	endedAt, err := time.Parse(time.RFC3339Nano, *session.EndedAt)
	if err != nil {
		return false
	}
	boundary, err := time.Parse(time.RFC3339Nano, timestamp)
	return err == nil && endedAt.After(boundary)
}

func collectorSourceRows(entries []sessionModelEntry, transcriptID, date string) []sessionModelEntry {
	rows := make([]sessionModelEntry, 0, len(entries))
	for _, entry := range entries {
		if !sessionMatches(entry.SessionID, transcriptID) || (date != "" && entry.SourceDate != date) {
			continue
		}
		rows = append(rows, entry)
	}
	return rows
}

func (p *plugin) loadCollectorCheckpoint(ctx context.Context, host pluginsdk.Host) (collectorCheckpoint, error) {
	value, found, err := host.GetState(ctx, collectorStateScope, collectorStateID, collectorStateKey)
	if err != nil {
		return collectorCheckpoint{}, err
	}
	checkpoint := collectorCheckpoint{Pending: make(map[string]collectorPending)}
	if found {
		encoded, marshalErr := json.Marshal(value)
		if marshalErr != nil {
			return collectorCheckpoint{}, marshalErr
		}
		if unmarshalErr := json.Unmarshal(encoded, &checkpoint); unmarshalErr != nil {
			return collectorCheckpoint{}, unmarshalErr
		}
		if checkpoint.Pending == nil {
			checkpoint.Pending = make(map[string]collectorPending)
		}
	}
	if checkpoint.LastScanAt == "" {
		checkpoint.LastScanAt = p.now().UTC().Format(time.RFC3339Nano)
	}
	return checkpoint, nil
}

func (p *plugin) recordCollectorActivation(ctx context.Context) error {
	host := p.Host()
	if host == nil {
		return errors.New("Host unavailable")
	}
	checkpoint, err := p.loadCollectorCheckpoint(ctx, host)
	if err != nil {
		return err
	}
	checkpoint.ActivationAt = p.now().UTC().Format(time.RFC3339Nano)
	return p.saveCollectorCheckpoint(ctx, host, checkpoint)
}

func (p *plugin) saveCollectorCheckpoint(ctx context.Context, host pluginsdk.Host, checkpoint collectorCheckpoint) error {
	encoded, err := json.Marshal(checkpoint)
	if err != nil {
		return err
	}
	var value map[string]any
	if err := json.Unmarshal(encoded, &value); err != nil {
		return err
	}
	return host.SetState(ctx, collectorStateScope, collectorStateID, collectorStateKey, value)
}

func listCollectorSessions(ctx context.Context, reader pluginsdk.SessionReader, since, terminalSince string, initialized bool, pending map[string]collectorPending) ([]pluginsdk.Session, error) {
	byID := make(map[string]pluginsdk.Session)
	activeFilter := pluginsdk.SessionFilter{States: []string{"CREATED", "STARTING", "RUNNING", "IDLE", "WAITING_FOR_INPUT"}}
	if initialized && since != "" {
		activeSince := since
		activeFilter.UpdatedSince = &activeSince
	}
	active, err := listAllSessionsWithFilter(ctx, reader, activeFilter)
	if err != nil {
		return nil, err
	}
	for _, session := range active {
		byID[session.ID] = session
	}
	if terminalSince != "" {
		terminal, err := listAllSessionsWithFilter(ctx, reader, pluginsdk.SessionFilter{States: []string{"COMPLETED", "FAILED", "CANCELLED"}, UpdatedSince: &terminalSince})
		if err != nil {
			return nil, err
		}
		for _, session := range terminal {
			byID[session.ID] = session
		}
	}
	ids := make([]string, 0, len(pending))
	for id := range pending {
		ids = append(ids, id)
	}
	if len(ids) > 0 {
		pendingSessions, err := listAllSessionsWithFilter(ctx, reader, pluginsdk.SessionFilter{
			SessionIDs: ids,
			States:     []string{"CREATED", "STARTING", "RUNNING", "IDLE", "WAITING_FOR_INPUT", "COMPLETED", "FAILED", "CANCELLED"},
		})
		if err != nil {
			return nil, err
		}
		for _, session := range pendingSessions {
			byID[session.ID] = session
		}
	}
	result := make([]pluginsdk.Session, 0, len(byID))
	for _, session := range byID {
		result = append(result, session)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result, nil
}

// collectorSessionDates is intentionally limited to scheduled collection's
// live coverage. The explicit historical import owns older source-local days.
func collectorSessionDates(session pluginsdk.Session, now time.Time) []string {
	if isActiveState(session.State) {
		return []string{collectionDate(now)}
	}
	end := now
	if session.EndedAt != nil {
		if parsed := parseSessionTime(*session.EndedAt); !parsed.IsZero() {
			end = parsed
		}
	} else if parsed := parseSessionTime(session.UpdatedAt); !parsed.IsZero() {
		end = parsed
	}
	return []string{collectionDate(end)}
}

func collectionDate(value time.Time) string {
	location := sourceLocation()
	local := value.In(location)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, location).Format("2006-01-02")
}

func nextCollectionDate(pending map[string]collectorPending, sessions []pluginsdk.Session, lastDate ...string) string {
	activeDates := make([]string, 0)
	terminalDates := make([]string, 0)
	for _, session := range sessions {
		item, ok := pending[session.ID]
		if !ok {
			continue
		}
		if isActiveState(session.State) {
			activeDates = append(activeDates, item.Dates...)
		} else {
			terminalDates = append(terminalDates, item.Dates...)
		}
	}
	// Start with active work, then rotate through every queued date so
	// repeatedly queued active days cannot starve terminal stabilization.
	dates := activeDates
	if len(dates) == 0 {
		dates = terminalDates
	}
	if len(dates) == 0 {
		return ""
	}
	if len(lastDate) > 0 && lastDate[0] != "" {
		dates = append(activeDates, terminalDates...)
		sort.Strings(dates)
		for _, date := range dates {
			if date > lastDate[0] {
				return date
			}
		}
	}
	sort.Strings(dates)
	return dates[0]
}

func containsDate(dates []string, target string) bool {
	for _, date := range dates {
		if date == target {
			return true
		}
	}
	return false
}

func removeDate(dates []string, target string) []string {
	result := dates[:0]
	for _, date := range dates {
		if date != target {
			result = append(result, date)
		}
	}
	return result
}

func parseSessionTime(value string) time.Time {
	if value == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}
	}
	return parsed
}

func sourceLocation() *time.Location {
	if location := tokscaleBucketTimezoneLocation(); location != nil {
		return location
	}
	if name := strings.TrimPrefix(strings.TrimSpace(os.Getenv("TZ")), ":"); name != "" {
		if location, err := time.LoadLocation(name); err == nil {
			return location
		}
	}
	return time.Local
}

func sourceTimezone() string {
	return resolveSourceTimezone(sourceLocation(), os.Readlink, platformSourceTimezone)
}

func resolveSourceTimezone(location *time.Location, readlink func(string) (string, error), fallback func() string) string {
	if name := location.String(); name != "" && name != "Local" {
		if _, err := time.LoadLocation(name); err == nil {
			return name
		}
	}

	// time.Local commonly reports only "Local" even when the process is using
	// an IANA zone. Recover the zone from the standard Unix localtime link so a
	// saved source date can be interpreted with the same DST rules by the Host.
	if target, err := readlink("/etc/localtime"); err == nil {
		if marker := "/zoneinfo/"; strings.Contains(target, marker) {
			name := target[strings.Index(target, marker)+len(marker):]
			if name != "" {
				return name
			}
		}
	}
	return fallback()
}

func listAllSessions(ctx context.Context, reader pluginsdk.SessionReader) ([]pluginsdk.Session, error) {
	return listAllSessionsWithFilter(ctx, reader, pluginsdk.SessionFilter{})
}

func listAllSessionsWithFilter(ctx context.Context, reader pluginsdk.SessionReader, filter pluginsdk.SessionFilter) ([]pluginsdk.Session, error) {
	var sessions []pluginsdk.Session
	page := pluginsdk.Page{Limit: 200}
	for {
		items, info, err := reader.List(ctx, filter, page)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, items...)
		if info == nil || !info.HasMore || info.NextCursor == "" {
			break
		}
		page.Cursor = info.NextCursor
	}
	return sessions, nil
}

func isActiveState(state string) bool {
	switch strings.ToUpper(state) {
	case "CREATED", "STARTING", "RUNNING", "IDLE", "WAITING_FOR_INPUT":
		return true
	default:
		return false
	}
}

func isTerminalState(state string) bool {
	switch strings.ToUpper(state) {
	case "COMPLETED", "FAILED", "CANCELLED":
		return true
	default:
		return false
	}
}

func responseForEntries(sessionID, acpID string, entries []sessionModelEntry, warn, high float64, now time.Time) sessionCostResponse {
	response := sessionCostResponse{
		GeneratedAt: now.UTC().Format(time.RFC3339), KandevSessionID: sessionID,
		ACPSessionID: acpID, Models: []sessionModel{}, WarnThreshold: warn, HighThreshold: high,
		Tokscale: InstallStatus{Installed: true}, Coverage: "missing", CostKnown: true,
	}
	response.presence = make(map[string]usagePresence)
	for _, entry := range entries {
		if !sessionMatches(entry.SessionID, acpID) {
			continue
		}
		if !response.Found {
			response.Coverage = "complete"
		}
		if entry.TokenCoverageComplete != nil && !*entry.TokenCoverageComplete {
			response.Coverage = "partial"
		}
		response.Found = true
		response.sourceEntries = append(response.sourceEntries, entry)
		response.Cost += entry.Cost
		response.Input += entry.Input
		response.Output += entry.Output
		response.CacheRead += entry.CacheRead
		response.CacheWrite += entry.CacheWrite
		response.Reasoning += entry.Reasoning
		presence := presenceForEntry(entry)
		total := entry.Input + entry.Output + entry.CacheRead + entry.CacheWrite + entry.Reasoning
		if presence.totalValue != nil {
			total = *presence.totalValue
		}
		response.Total += total
		response.CostKnown = response.CostKnown && presence.cost
		response.presence[usagePresenceKey(entry.Model, entry.Provider)] = presence
		response.PriceUnverified = response.PriceUnverified || entry.PriceUnverified
		response.Models = append(response.Models, sessionModel{
			PriceUnverified: entry.PriceUnverified,
			Model:           entry.Model, Input: entry.Input, Output: entry.Output, CacheRead: entry.CacheRead,
			CacheWrite: entry.CacheWrite, Reasoning: entry.Reasoning, Provider: entry.Provider, Cost: entry.Cost,
		})
	}
	sourceDisplay(&response)
	if response.CostKnown && response.Turns > 0 {
		response.CostPerTurn = response.Cost / float64(response.Turns)
	}
	return response
}

func (p *plugin) persistCollectorUsage(ctx context.Context, pending collectorPending, session pluginsdk.Session, response *sessionCostResponse, coverage usageCoverage) (collectorPending, error) {
	workspace := pending.WorkspaceID
	if workspace == "" {
		task, err := p.Host().Tasks().Get(ctx, session.TaskID)
		if err != nil {
			return pending, err
		}
		if task == nil {
			return pending, errors.New("usage task unavailable before binding")
		}
		workspace = task.WorkspaceID
	}
	var target pluginsdk.UsageCollectionTargetV1
	var err error
	if session.ACPSessionID == "" {
		target, err = p.resolveCurrentUsageTargetByBinding(ctx, workspace, session.TaskID, session.ID, pending.SubjectBinding)
	} else {
		target, err = p.resolveUsageTarget(ctx, workspace, session.TaskID, session.ID, session.ACPSessionID, pending.SubjectBinding)
	}
	if err != nil {
		return pending, err
	}
	pending.SubjectBinding, pending.WorkspaceID = target.SubjectBinding, workspace
	return pending, p.persistOwnershipUsage(ctx, workspace, &target, coverage, false, reportPriorityCollector, reportTimeout)
}

// Keep only days actually observed active. This bounded queue is not history
// discovery; current sampling and final work share the existing date rotation.
func addObservedRollover(pending *collectorPending, date string) {
	if date == "" || containsDate(pending.RolloverDates, date) {
		return
	}
	pending.RolloverDates = append(pending.RolloverDates, date)
	sort.Strings(pending.RolloverDates)
	if len(pending.RolloverDates) > maxObservedRolloverDays {
		old := pending.RolloverDates[0]
		pending.RolloverDates = pending.RolloverDates[1:]
		delete(pending.DateAttempts, old)
	}
}

func finishObservedDate(pending *collectorPending, date string) {
	if pending.DateAttempts == nil {
		pending.DateAttempts = make(map[string]int)
	}
	pending.DateAttempts[date]++
	if pending.DateAttempts[date] >= maxFinalCollectionAttempts {
		pending.Dates = removeDate(pending.Dates, date)
		pending.RolloverDates = removeDate(pending.RolloverDates, date)
		delete(pending.DateAttempts, date)
	}
}
