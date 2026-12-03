package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"digitdns/internal/blocklist"
	"digitdns/internal/core/matcher"
	"digitdns/internal/database"
	"digitdns/internal/filterpresets"
	"digitdns/internal/netresolve"
)

const (
	filterFetchTimeout   = 2 * time.Minute
	filterMaxBytes       = 64 << 20
	filterUpdateCheck    = 15 * time.Minute
	filterListNameMax    = 80
	filterUploadMaxBytes = 16 << 20
	// customRulesCacheKey names the parsed operator rules in the per-list cache.
	// It cannot collide with a generated list ID (16 hex characters).
	customRulesCacheKey = "\x00custom-rules"
)

// FilteringStatus is the dashboard/API view of the filter subsystem.
type FilteringStatus struct {
	Settings            database.FilteringSettings `json:"settings"`
	Lists               []database.FilterList      `json:"lists"`
	Presets             []filterpresets.Preset     `json:"presets"`
	PresetCounts        []database.PresetCount     `json:"preset_counts"`
	PresetCountsRunning bool                       `json:"preset_counts_running"`
	TotalRules          int                        `json:"total_rules"`
	TotalDomains        int                        `json:"total_domains"`
	Updating            []string                   `json:"updating"`
	AllowlistSources    []database.AllowlistSource `json:"allowlist_sources"`
}

// PresetSkip explains why a selected preset was not installed.
type PresetSkip struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// PresetAddResult is the batch add response for the preset picker.
type PresetAddResult struct {
	Added   []database.FilterList `json:"added"`
	Skipped []PresetSkip          `json:"skipped"`
	Failed  []PresetSkip          `json:"failed"`
}

var ErrDuplicateFilterList = fmt.Errorf("list URL is already configured")

// FilterService owns blocklist downloads, the compiled snapshot and the policy.
// Downloads and parsing happen in background goroutines; the DNS hot path only
// reads the immutable index installed in the matcher.
type FilterService struct {
	db      *database.DB
	matcher *matcher.Matcher
	client  *http.Client

	settings atomic.Pointer[database.FilteringSettings]
	rules    atomic.Int64
	// domains is the number of unique blocked names in the compiled index.
	// It is not the sum of per-list domain_count values: two lists can contain
	// the same name, and the DNS matcher only stores it once.
	domains atomic.Int64

	buildMu  sync.Mutex
	updateMu sync.Mutex
	stateMu  sync.RWMutex
	updating map[string]bool

	// saveMu guards the final write of a background refresh against a delete.
	// Without it, deleting a list while its first download is still running can
	// let the refresh save the record back after the delete removed it.
	saveMu  sync.Mutex
	deleted map[string]bool

	countMu      sync.RWMutex
	presetCounts map[string]database.PresetCount
	countRunning atomic.Bool

	// parsed caches each list's compiled index. A refresh used to call Analyze
	// for the stats and then Build reparsed every enabled list, so one changed
	// list cost N parses. The cache turns a rebuild into a map merge.
	parsedMu sync.Mutex
	parsed   map[string]parsedList

	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	started   atomic.Bool
	jobs      sync.WaitGroup
}

type parsedList struct {
	index *blocklist.Index
	stats blocklist.Stats
	text  string
}

func NewFilterService(db *database.DB, m *matcher.Matcher) *FilterService {
	return &FilterService{
		db:           db,
		matcher:      m,
		updating:     make(map[string]bool),
		deleted:      make(map[string]bool),
		presetCounts: make(map[string]database.PresetCount),
		parsed:       make(map[string]parsedList),
		stop:         make(chan struct{}),
		done:         make(chan struct{}),
		client: &http.Client{
			Timeout: filterFetchTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return fmt.Errorf("too many redirects")
				}
				// A public list URL must not redirect the updater onto an
				// internal address.
				return validateListURL(req.URL.String())
			},
		},
	}
}

// Start loads policy, publishes the first snapshot asynchronously and starts the
// periodic updater. DNS is already accepting while the snapshot builds.
func (s *FilterService) Start() {
	if !s.started.CompareAndSwap(false, true) {
		return
	}
	settings, err := s.db.LoadFilteringSettings()
	if err != nil {
		log.Printf("[Filters] could not read filtering settings; using defaults: %v", err)
		settings = database.DefaultFilteringSettings()
	}
	settings = settings.Normalize()
	s.settings.Store(&settings)
	if counts, err := s.db.ListPresetCounts(); err == nil {
		s.countMu.Lock()
		for _, count := range counts {
			s.presetCounts[count.PresetID] = count
		}
		s.countMu.Unlock()
	}
	s.async(s.rebuild)
	go s.loop()
	log.Printf("[Filters] filtering=%v mode=%s ttl=%ds interval=%dh", settings.Enabled, settings.BlockMode, settings.BlockTTL, settings.UpdateIntervalHours)
}

func (s *FilterService) Close() {
	if s == nil || !s.started.Load() {
		return
	}
	s.closeOnce.Do(func() {
		close(s.stop)
		<-s.done
		s.jobs.Wait()
	})
}

func (s *FilterService) loop() {
	ticker := time.NewTicker(filterUpdateCheck)
	defer ticker.Stop()
	defer close(s.done)
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.refreshDue()
		}
	}
}

// BlockPolicy is read by the DNS handler for every blocked answer. It reads an
// atomic settings pointer, not the database.
func (s *FilterService) BlockPolicy() (mode string, ttl uint32) {
	if s == nil {
		return database.FilterBlockNullIP, database.DefaultFilteringBlockTTL
	}
	settings := s.settings.Load()
	if settings == nil {
		return database.FilterBlockNullIP, database.DefaultFilteringBlockTTL
	}
	return settings.BlockMode, uint32(settings.BlockTTL)
}

func (s *FilterService) Settings() database.FilteringSettings {
	if settings := s.settings.Load(); settings != nil {
		return *settings
	}
	return database.DefaultFilteringSettings()
}

func (s *FilterService) SaveSettings(settings database.FilteringSettings) error {
	if err := settings.Validate(); err != nil {
		return err
	}
	settings = settings.Normalize()
	if err := s.db.SaveFilteringSettings(settings); err != nil {
		return err
	}
	s.settings.Store(&settings)
	s.async(s.rebuild)
	return nil
}

func (s *FilterService) Lists() ([]database.FilterList, error) {
	return s.db.ListFilterLists()
}

func (s *FilterService) Status() (FilteringStatus, error) {
	lists, err := s.db.ListFilterLists()
	if err != nil {
		return FilteringStatus{}, err
	}
	s.stateMu.RLock()
	updating := make([]string, 0, len(s.updating))
	for id, active := range s.updating {
		if active {
			updating = append(updating, id)
		}
	}
	s.stateMu.RUnlock()
	s.countMu.RLock()
	counts := make([]database.PresetCount, 0, len(s.presetCounts))
	for _, count := range s.presetCounts {
		counts = append(counts, count)
	}
	s.countMu.RUnlock()
	allowSources, _ := s.db.ListAllowlistSources("")
	return FilteringStatus{
		Settings:            s.Settings(),
		Lists:               lists,
		Presets:             filterpresets.All(),
		PresetCounts:        counts,
		PresetCountsRunning: s.countRunning.Load(),
		TotalRules:          int(s.rules.Load()),
		TotalDomains:        int(s.domains.Load()),
		Updating:            updating,
		AllowlistSources:    allowSources,
	}, nil
}

// AddList creates a source and starts its first download/build in the background.
func (s *FilterService) AddList(name, listURL, content string) (database.FilterList, error) {
	return s.AddListWithMeta(name, listURL, content, "", "", "")
}

// AddListWithMeta is AddList plus the preset/homepage metadata shown in the
// installed-list row. Duplicate source URLs are rejected before a second copy is
// downloaded.
func (s *FilterService) AddListWithMeta(name, listURL, content, homepage, license, presetID string) (database.FilterList, error) {
	return s.addListWithMeta(name, listURL, content, homepage, license, presetID, true)
}

// addListWithMeta is AddListWithMeta with control over Default membership. A
// list installed from a filtering profile is enabled for that profile but not
// for Default.
func (s *FilterService) addListWithMeta(name, listURL, content, homepage, license, presetID string, enabledForDefault bool) (database.FilterList, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = strings.TrimSpace(listURL)
	}
	if name == "" {
		name = "Uploaded list"
	}
	if len(name) > filterListNameMax {
		name = name[:filterListNameMax]
	}
	listURL = strings.TrimSpace(listURL)
	if listURL != "" {
		if err := validateListURL(listURL); err != nil {
			return database.FilterList{}, err
		}
		lists, _ := s.db.ListFilterLists()
		for _, existing := range lists {
			if existing.URL == listURL {
				return existing, ErrDuplicateFilterList
			}
		}
	}
	homepage = strings.TrimSpace(homepage)
	if homepage != "" {
		u, err := url.Parse(homepage)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return database.FilterList{}, fmt.Errorf("homepage must be an http or https URL")
		}
	}
	if listURL == "" && strings.TrimSpace(content) == "" {
		return database.FilterList{}, fmt.Errorf("a list URL or an uploaded file is required")
	}
	if len(content) > filterUploadMaxBytes {
		return database.FilterList{}, fmt.Errorf("uploaded list is larger than %d bytes", filterUploadMaxBytes)
	}
	id, err := newFilterID()
	if err != nil {
		return database.FilterList{}, err
	}
	list := database.FilterList{
		ID:             id,
		Name:           name,
		URL:            listURL,
		Homepage:       homepage,
		License:        strings.TrimSpace(license),
		PresetID:       strings.TrimSpace(presetID),
		Enabled:        enabledForDefault,
		Format:         "auto",
		SourceUploaded: content != "",
	}
	if err := s.db.SaveFilterList(list); err != nil {
		return database.FilterList{}, err
	}
	if content != "" {
		if err := s.db.SaveFilterSource(id, content); err != nil {
			return list, err
		}
	}
	s.async(func() { s.refreshOne(id, content) })
	return list, nil
}

// EnsurePresetCounts starts a background scan for catalogue rows that are not
// installed and whose cached domain count is stale. The page keeps serving with
// "counting…" placeholders; DNS never waits for a catalogue download.
func (s *FilterService) EnsurePresetCounts() {
	if s == nil || s.countRunning.Load() {
		return
	}
	lists, err := s.db.ListFilterLists()
	if err != nil {
		return
	}
	installed := make(map[string]bool, len(lists))
	for _, list := range lists {
		if list.URL != "" {
			installed[list.URL] = true
		}
	}
	s.countMu.RLock()
	stale := false
	for _, preset := range filterpresets.All() {
		if installed[preset.URL] {
			continue
		}
		count, ok := s.presetCounts[preset.ID]
		if !ok || count.LastUpdated.IsZero() || time.Since(count.LastUpdated) >= 24*time.Hour {
			stale = true
			break
		}
		if count.LastError != "" && time.Since(count.LastUpdated) >= time.Hour {
			stale = true
			break
		}
	}
	s.countMu.RUnlock()
	if !stale || !s.countRunning.CompareAndSwap(false, true) {
		return
	}
	s.async(func() {
		defer s.countRunning.Store(false)
		s.scanPresetCounts(installed)
	})
}

func (s *FilterService) scanPresetCounts(installed map[string]bool) {
	queue := make([]filterpresets.Preset, 0, len(filterpresets.All()))
	for _, preset := range filterpresets.All() {
		if installed[preset.URL] {
			continue
		}
		count, ok := s.getPresetCount(preset.ID)
		if ok && !count.LastUpdated.IsZero() && time.Since(count.LastUpdated) < 24*time.Hour && count.LastError == "" {
			continue
		}
		if ok && count.LastError != "" && time.Since(count.LastUpdated) < time.Hour {
			continue
		}
		queue = append(queue, preset)
	}
	sem := make(chan struct{}, 2)
	var wg sync.WaitGroup
	for _, preset := range queue {
		wg.Add(1)
		go func(p filterpresets.Preset) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			s.countPreset(p)
		}(preset)
	}
	wg.Wait()
}

func (s *FilterService) countPreset(preset filterpresets.Preset) {
	existing, _ := s.getPresetCount(preset.ID)
	body, etag, lastModified, notModified, err := s.fetch(preset.URL, existing.ETag, existing.LastModified)
	count := database.PresetCount{PresetID: preset.ID, ETag: existing.ETag, LastModified: existing.LastModified}
	if err != nil {
		count.LastUpdated = time.Now()
		count.LastError = err.Error()
		s.savePresetCount(count)
		return
	}
	if notModified {
		count = existing
		count.LastUpdated = time.Now()
		count.LastError = ""
		s.savePresetCount(count)
		return
	}
	stats := blocklist.Analyze(body)
	count.DomainCount = stats.Domains
	count.RuleCount = stats.Blocked
	count.Bytes = len(body)
	count.LastUpdated = time.Now()
	count.LastError = ""
	count.ETag = etag
	count.LastModified = lastModified
	s.savePresetCount(count)
}

func (s *FilterService) getPresetCount(id string) (database.PresetCount, bool) {
	s.countMu.RLock()
	defer s.countMu.RUnlock()
	count, ok := s.presetCounts[id]
	return count, ok
}

func (s *FilterService) savePresetCount(count database.PresetCount) {
	s.countMu.Lock()
	s.presetCounts[count.PresetID] = count
	s.countMu.Unlock()
	_ = s.db.SavePresetCount(count)
}

// AddPresets installs the selected catalogue entries in one batch. A preset
// already present by source URL is skipped rather than downloaded twice.
func (s *FilterService) AddPresets(ids []string) PresetAddResult {
	var result PresetAddResult
	for _, id := range ids {
		preset, ok := filterpresets.ByID(id)
		if !ok {
			result.Failed = append(result.Failed, PresetSkip{ID: id, Reason: "unknown preset"})
			continue
		}
		list, err := s.AddListWithMeta(preset.Name, preset.URL, "", preset.Homepage, preset.License, preset.ID)
		switch {
		case err == nil:
			result.Added = append(result.Added, list)
		case err == ErrDuplicateFilterList:
			result.Skipped = append(result.Skipped, PresetSkip{ID: id, Name: preset.Name, Reason: "already installed"})
		default:
			result.Failed = append(result.Failed, PresetSkip{ID: id, Name: preset.Name, Reason: err.Error()})
		}
	}
	return result
}

func (s *FilterService) UpdateList(id string) {
	s.async(func() { s.refreshOne(id, "") })
}

func (s *FilterService) DeleteList(id string) error {
	s.saveMu.Lock()
	s.deleted[id] = true
	err := s.db.DeleteFilterList(id)
	s.saveMu.Unlock()
	if err != nil {
		s.saveMu.Lock()
		delete(s.deleted, id)
		s.saveMu.Unlock()
		return err
	}
	// A deleted list must not linger in a profile's selection. Remove the ID
	// from every profile in one pass; assignments to deleted profiles already
	// fall back to Default at query time.
	if profiles, listErr := s.db.ListFilterProfiles(); listErr == nil {
		for _, p := range profiles {
			kept := p.ListIDs[:0]
			for _, listID := range p.ListIDs {
				if listID != id {
					kept = append(kept, listID)
				}
			}
			if len(kept) != len(p.ListIDs) {
				p.ListIDs = kept
				_ = s.db.SaveFilterProfile(p)
			}
		}
	}
	s.forgetParsed(id)
	s.async(s.rebuild)
	return nil
}

// saveRefreshedList writes a background refresh only while the list still
// exists. DeleteList takes the same lock, so a delete either happens before the
// save (and wins) or after it (and removes what was just written).
func (s *FilterService) saveRefreshedList(list database.FilterList) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	if s.deleted[list.ID] {
		return nil
	}
	return s.db.SaveFilterList(list)
}

func (s *FilterService) saveRefreshedListAndSource(list database.FilterList, text string) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	if s.deleted[list.ID] {
		return nil
	}
	if text != "" {
		if err := s.db.SaveFilterSource(list.ID, text); err != nil {
			return err
		}
	}
	return s.db.SaveFilterList(list)
}

func (s *FilterService) SetListEnabled(id string, enabled bool) error {
	list, err := s.db.GetFilterList(id)
	if err != nil {
		return err
	}
	if list == nil {
		return fmt.Errorf("filter list not found")
	}
	list.Enabled = enabled
	if err := s.db.SaveFilterList(*list); err != nil {
		return err
	}
	s.async(s.rebuild)
	return nil
}

func (s *FilterService) RefreshAll() {
	s.async(func() {
		lists, err := s.db.ListFilterLists()
		if err != nil {
			log.Printf("[Filters] refresh all: %v", err)
			return
		}
		used := s.profileListIDs()
		changed := false
		for _, list := range lists {
			if list.Enabled || used[list.ID] {
				if s.refreshOneInternal(list.ID, "", false) {
					changed = true
				}
			}
		}
		if changed {
			s.rebuild()
		}
	})
}

// async tracks background work so Close can drain it before the database closes.
func (s *FilterService) async(fn func()) {
	s.jobs.Add(1)
	go func() {
		defer s.jobs.Done()
		fn()
	}()
}

// profileListIDs returns the lists referenced by any enabled custom profile.
// Those lists must keep refreshing even when they are not enabled for Default.
func (s *FilterService) profileListIDs() map[string]bool {
	used := map[string]bool{}
	profiles, err := s.db.ListFilterProfiles()
	if err != nil {
		return used
	}
	for _, p := range profiles {
		if !p.Enabled {
			continue
		}
		for _, id := range p.ListIDs {
			used[id] = true
		}
	}
	return used
}

func (s *FilterService) refreshDue() {
	lists, err := s.db.ListFilterLists()
	if err != nil {
		return
	}
	interval := time.Duration(s.Settings().UpdateIntervalHours) * time.Hour
	now := time.Now()
	changed := false
	used := s.profileListIDs()
	for _, list := range lists {
		if (!list.Enabled && !used[list.ID]) || list.URL == "" {
			continue
		}
		if list.LastUpdated.IsZero() || now.Sub(list.LastUpdated) >= interval {
			if s.refreshOneInternal(list.ID, "", false) {
				changed = true
			}
		}
	}
	if changed {
		s.rebuild()
	}
}

func (s *FilterService) refreshOne(id, inlineContent string) {
	s.refreshOneInternal(id, inlineContent, true)
}

// refreshOneInternal refreshes one list and reports whether its stored content
// changed. Callers that refresh several lists in one pass pass rebuildNow=false
// and rebuild once afterwards, instead of paying a full merge per list.
func (s *FilterService) refreshOneInternal(id, inlineContent string, rebuildNow bool) bool {
	s.updateMu.Lock()
	defer s.updateMu.Unlock()

	list, err := s.db.GetFilterList(id)
	if err != nil || list == nil {
		return false
	}
	s.stateMu.Lock()
	s.updating[id] = true
	s.stateMu.Unlock()
	defer func() {
		s.stateMu.Lock()
		delete(s.updating, id)
		s.stateMu.Unlock()
	}()

	text := inlineContent
	if text == "" {
		text, _ = s.db.GetFilterSource(id)
	}
	etag, lastModified := list.ETag, list.LastModified
	changed := false

	if list.URL != "" {
		body, newETag, newLastModified, notModified, err := s.fetch(list.URL, etag, lastModified)
		if err != nil {
			list.LastError = err.Error()
			_ = s.saveRefreshedList(*list)
			log.Printf("[Filters] %s: %v", list.Name, err)
			return false
		}
		if notModified {
			// A conditional refresh must not parse the whole body just to report
			// counts. Reuse the cached parse when it describes the stored text;
			// only a cache miss falls back to one parse.
			if strings.TrimSpace(text) != "" {
				parsed, ok := s.parsedFor(id, text)
				if !ok {
					parsed = s.parseList(list.Name, text, false)
					s.rememberParsed(id, parsed)
				}
				list.RuleCount = parsed.stats.Blocked
				list.DomainCount = parsed.stats.Domains
				list.AllowedCount = parsed.stats.Allowed
				list.Skipped = parsed.stats.Skipped
				list.Bytes = len(text)
			}
			list.LastUpdated = time.Now()
			list.LastError = ""
			_ = s.saveRefreshedList(*list)
			return false
		}
		text = body
		list.ETag = newETag
		list.LastModified = newLastModified
		changed = true
	}
	if strings.TrimSpace(text) == "" {
		list.LastError = "list is empty"
		_ = s.saveRefreshedList(*list)
		return false
	}

	// Parse once. The same compiled index is what rebuild merges, so the body is
	// not read and parsed a second time a few milliseconds later.
	parsed := s.parseList(list.Name, text, false)
	s.rememberParsed(id, parsed)
	list.RuleCount = parsed.stats.Blocked
	list.DomainCount = parsed.stats.Domains
	list.AllowedCount = parsed.stats.Allowed
	list.Skipped = parsed.stats.Skipped
	list.Bytes = len(text)
	list.LastUpdated = time.Now()
	list.LastError = ""
	if err := s.saveRefreshedListAndSource(*list, text); err != nil {
		list.LastError = err.Error()
		_ = s.saveRefreshedList(*list)
		log.Printf("[Filters] save %s: %v", list.Name, err)
		return false
	}
	if rebuildNow {
		s.rebuild()
	}
	return changed || inlineContent != ""
}

func (s *FilterService) parsedFor(id, text string) (parsedList, bool) {
	s.parsedMu.Lock()
	defer s.parsedMu.Unlock()
	entry, ok := s.parsed[id]
	if !ok || entry.text != text {
		return parsedList{}, false
	}
	return entry, true
}

func (s *FilterService) rememberParsed(id string, entry parsedList) {
	s.parsedMu.Lock()
	s.parsed[id] = entry
	s.parsedMu.Unlock()
}

func (s *FilterService) forgetParsed(id string) {
	s.parsedMu.Lock()
	delete(s.parsed, id)
	s.parsedMu.Unlock()
}

func (s *FilterService) parseList(name, text string, allowRegex bool) parsedList {
	index, stats := blocklist.ParseSource(blocklist.Source{
		Name:       name,
		Text:       text,
		Enabled:    true,
		AllowRegex: allowRegex,
	})
	return parsedList{index: index, stats: stats, text: text}
}

func (s *FilterService) rebuild() {
	s.buildMu.Lock()
	defer s.buildMu.Unlock()

	settings, err := s.db.LoadFilteringSettings()
	if err != nil {
		log.Printf("[Filters] rebuild settings: %v", err)
		return
	}
	settings = settings.Normalize()
	s.settings.Store(&settings)
	if !settings.Enabled {
		s.matcher.SetFilterIndexes(nil, nil)
		s.rules.Store(0)
		s.domains.Store(0)
		return
	}
	lists, err := s.db.ListFilterLists()
	if err != nil {
		log.Printf("[Filters] rebuild lists: %v", err)
		return
	}
	indices := make([]*blocklist.Index, 0, len(lists)+1)
	listIndexes := make(map[string]*blocklist.Index, len(lists))
	for _, list := range lists {
		text, err := s.db.GetFilterSource(list.ID)
		if err != nil || strings.TrimSpace(text) == "" {
			continue
		}
		parsed, ok := s.parsedFor(list.ID, text)
		if !ok {
			parsed = s.parseList(list.Name, text, false)
			s.rememberParsed(list.ID, parsed)
		}
		// Every installed list is available to a filtering profile. Only lists
		// enabled for Default join the merged default index.
		listIndexes[list.ID] = parsed.index
		if list.Enabled {
			indices = append(indices, parsed.index)
		}
	}
	var customRulesIndex *blocklist.Index
	if trimmed := strings.TrimSpace(settings.CustomRules); trimmed != "" {
		parsed, ok := s.parsedFor(customRulesCacheKey, trimmed)
		if !ok {
			parsed = s.parseList("Custom rules", trimmed, true)
			s.rememberParsed(customRulesCacheKey, parsed)
		}
		indices = append(indices, parsed.index)
		customRulesIndex = parsed.index
	}
	globalAllowDomains := append([]string(nil), settings.Allowlist...)
	if sources, err := s.db.ListAllowlistSources(""); err == nil {
		for _, source := range sources {
			if source.Disabled {
				continue
			}
			globalAllowDomains = append(globalAllowDomains, source.Domains...)
		}
	}
	index := blocklist.Merge(indices, globalAllowDomains)
	profiles := make(map[string]matcher.FilterProfileIndex)
	// A no-filtering profile is explicit: it must not fall through to Default.
	profiles[FilterProfileNoneID] = matcher.FilterProfileIndex{}
	if stored, err := s.db.ListFilterProfiles(); err == nil {
		for _, profile := range stored {
			if !profile.Enabled {
				continue
			}
			pi := matcher.FilterProfileIndex{AllowOnly: profile.AllowOnly}
			// Allowlist-only is the whole policy: selected blocklists are kept on
			// the profile for later, but they are not consulted or compiled here.
			if !profile.AllowOnly {
				if customRulesIndex != nil {
					pi.Lists = append(pi.Lists, customRulesIndex)
				}
				for _, listID := range profile.ListIDs {
					if idx := listIndexes[listID]; idx != nil {
						pi.Lists = append(pi.Lists, idx)
					}
				}
			}
			profileAllow := append([]string(nil), profile.Allowlist...)
			if sources, err := s.db.ListAllowlistSources(profile.ID); err == nil {
				for _, source := range sources {
					if source.Disabled {
						continue
					}
					profileAllow = append(profileAllow, source.Domains...)
				}
			}
			if len(globalAllowDomains) > 0 {
				pi.Allow = append(pi.Allow, blocklist.Merge(nil, globalAllowDomains))
			}
			if len(profileAllow) > 0 {
				pi.Allow = append(pi.Allow, blocklist.Merge(nil, profileAllow))
			}
			profiles[profile.ID] = pi
		}
	}
	count := index.RuleCount()
	domains := index.DomainCount()
	if count == 0 {
		// No rules means no extra lookup on the query path. Allowlist-only
		// configurations also land here.
		s.matcher.SetFilterIndexes(nil, profiles)
		s.rules.Store(0)
		s.domains.Store(0)
		return
	}
	s.matcher.SetFilterIndexes(index, profiles)
	s.rules.Store(int64(count))
	s.domains.Store(int64(domains))
	log.Printf("[Filters] compiled %d lookup rules (%d exact + %d suffix + %d regex) / %d unique domains from %d list(s)",
		count, index.ExactCount(), index.SuffixCount(), index.RegexCount(), domains, len(indices))
}

func (s *FilterService) fetch(rawURL, etag, lastModified string) (body, newETag, newLastModified string, notModified bool, err error) {
	body, newETag, newLastModified, notModified, err = s.fetchOnce(rawURL, etag, lastModified)
	if err == nil {
		return body, newETag, newLastModified, notModified, nil
	}
	// GitHub's raw host is the source of every bundled preset, and a host whose
	// resolver is a VPN's or a filtering DNS server can fail to reach it while a
	// CDN still answers. The mirror is a fallback, not a replacement: the
	// primary error is what surfaces when both fail.
	mirror := githubRawMirror(rawURL)
	if mirror == "" {
		return "", "", "", false, err
	}
	mBody, mETag, mModified, mNotModified, mErr := s.fetchOnce(mirror, "", "")
	if mErr != nil {
		return "", "", "", false, err
	}
	log.Printf("[Filters] %s: primary download failed (%v); used the CDN mirror", rawURL, err)
	return mBody, mETag, mModified, mNotModified, nil
}

// fetchOnce performs one list download against one URL. Kept separate from the
// mirror wrapper so a failed primary keeps its own error and the retry does not
// carry a validator that belongs to a different host.
func (s *FilterService) fetchOnce(rawURL, etag, lastModified string) (body, newETag, newLastModified string, notModified bool, err error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return "", "", "", false, err
	}
	req.Header.Set("User-Agent", "DigitDNS-FilterUpdater/1.0")
	req.Header.Set("Accept", "text/plain, */*;q=0.5")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if lastModified != "" {
		req.Header.Set("If-Modified-Since", lastModified)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return "", "", "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return "", etag, lastModified, true, nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", "", false, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, filterMaxBytes+1))
	if err != nil {
		return "", "", "", false, err
	}
	if len(data) > filterMaxBytes {
		return "", "", "", false, fmt.Errorf("list is larger than %d bytes", filterMaxBytes)
	}
	return string(data), resp.Header.Get("ETag"), resp.Header.Get("Last-Modified"), false, nil
}

// githubRawMirror rewrites a raw.githubusercontent.com URL to jsDelivr's CDN
// form. jsDelivr serves the same repository bytes from a different host, which
// is what lets an install whose DNS cannot resolve GitHub keep updating its
// blocklists. Any other URL returns "" and keeps the original error.
func githubRawMirror(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if !strings.EqualFold(u.Host, "raw.githubusercontent.com") {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 4 {
		return ""
	}
	return "https://cdn.jsdelivr.net/gh/" + parts[0] + "/" + parts[1] + "@" + parts[2] + "/" + strings.Join(parts[3:], "/")
}

func validateListURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid list URL")
	}
	if u.Scheme != "https" {
		return fmt.Errorf("list URLs must use HTTPS")
	}
	host := u.Hostname()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	addrs, err := netresolve.NewSystem().LookupNetIP(ctx, host)
	if err != nil || len(addrs) == 0 {
		return fmt.Errorf("could not resolve list host")
	}
	for _, addr := range addrs {
		ip := net.IP(addr.Unmap().AsSlice())
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
			return fmt.Errorf("list URL must resolve to a public address")
		}
	}
	return nil
}

func newFilterID() (string, error) {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}
