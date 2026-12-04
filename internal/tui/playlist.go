package tui

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"player2/internal/meta"
	"player2/internal/player"
	"player2/internal/queue"
)

// playerEventMsg carries one event from the playback engine. ok is false when
// the event channel has been closed; the model must not resubscribe then.
type playerEventMsg struct {
	event player.Event
	ok    bool
}

// transportKind identifies a serialized playback-changing operation.
type transportKind int

const (
	transportPlay transportKind = iota
	transportSeek
	transportStop
)

// transportAction is one queued Play, Seek, or Stop request. preview marks a
// Play that started one-off playback outside the queue so replacing it can
// clear the preview state instead of leaving it stuck.
type transportAction struct {
	kind    transportKind
	tab     int
	item    queue.Item
	status  string
	delta   time.Duration
	seq     uint64
	preview bool
}

// transportResultMsg reports the outcome of one serialized transport
// operation. seq identifies the request so a stale result cannot apply its
// status over a newer request.
type transportResultMsg struct {
	seq        uint64
	kind       transportKind
	tab        int
	generation uint64
	status     string
	delta      time.Duration
	err        error
}

// queueRestoredMsg is the result of loading saved playlist tabs. epoch records
// the queue generation when the load started so a late result cannot overwrite
// a queue changed in the meantime.
type queueRestoredMsg struct {
	active  int
	tabs    []queue.TabSnapshot
	skipped int
	err     error
	epoch   uint64
}

// queueSavedMsg is the result of an asynchronous queue save.
type queueSavedMsg struct {
	err error
}

// queueMetadataMsg carries probed metadata for one queue item in one tab.
type queueMetadataMsg struct {
	tab  int
	id   uint64
	path string
	info meta.Info
	err  error
}

// probeKey identifies an in-flight probe by tab and item ID. IDs restart at 1
// in every tab, so the tab index is part of the identity.
type probeKey struct {
	tab int
	id  uint64
}

// probeConcurrency bounds how many metadata probes may run at once.
const probeConcurrency = 4

// playlistBodyRows is the number of list rows available below the active tab's
// title and optional name row.
func (m *Model) playlistBodyRows() int {
	return m.playlistBodyRowsFor(m.activeTab)
}

// playlistBodyRowsFor returns the list rows available for tab, accounting for
// the name row that tab would show while active.
func (m *Model) playlistBodyRowsFor(tab int) int {
	rows := m.height - headerRows - footerRows - 1
	if m.tabName(tab) != "" {
		rows--
	}
	return max(rows, 1)
}

// tabName returns tab's display name, or "" when unset.
func (m *Model) tabName(tab int) string {
	if tab < 0 || tab >= tabCount {
		return ""
	}
	return strings.TrimSpace(m.tabs[tab].name)
}

// playlistBoundsFor clamps a selection and scroll offset for count items and
// rows visible rows, keeping the selection on screen.
func playlistBoundsFor(selected, offset, count, rows int) (int, int) {
	if count <= 0 || rows <= 0 {
		return 0, 0
	}
	if selected < 0 {
		selected = 0
	}
	if selected >= count {
		selected = count - 1
	}

	if offset < 0 {
		offset = 0
	}
	if maxOffset := max(count-rows, 0); offset > maxOffset {
		offset = maxOffset
	}
	if selected < offset {
		offset = selected
	}
	if selected >= offset+rows {
		offset = selected - rows + 1
	}
	return selected, offset
}

// playlistBounds clamps the active tab's selection and scroll offset.
func (m *Model) playlistBounds(count, rows int) (selected, offset int) {
	return playlistBoundsFor(m.playlistSelected, m.playlistOffset, count, rows)
}

// tabSelection returns tab's remembered selection and offset. The active tab
// keeps those values in the model's top-level fields.
func (m *Model) tabSelection(tab int) (selected, offset int) {
	if tab == m.activeTab {
		return m.playlistSelected, m.playlistOffset
	}
	if tab < 0 || tab >= tabCount {
		return 0, 0
	}
	return m.tabs[tab].selected, m.tabs[tab].offset
}

// setTabSelection stores selection and offset for tab.
func (m *Model) setTabSelection(tab, selected, offset int) {
	if tab == m.activeTab {
		m.playlistSelected = selected
		m.playlistOffset = offset
		return
	}
	if tab < 0 || tab >= tabCount {
		return
	}
	m.tabs[tab].selected = selected
	m.tabs[tab].offset = offset
}

// clampTabSelection keeps tab's selection and offset valid for its queue and
// the current terminal size.
func (m *Model) clampTabSelection(tab int) {
	if tab < 0 || tab >= tabCount {
		return
	}
	selected, offset := m.tabSelection(tab)
	selected, offset = playlistBoundsFor(selected, offset, len(m.playlistVisibleItemsFor(tab)), m.playlistBodyRowsFor(tab))
	m.setTabSelection(tab, selected, offset)
}

// clampPlaylist keeps the selection and offset valid for the current queue and
// terminal size.
func (m *Model) clampPlaylist() {
	selected, offset := m.playlistBounds(len(m.playlistVisibleItems()), m.playlistBodyRows())
	m.playlistSelected = selected
	m.playlistOffset = offset
}

// switchTab makes index the visible playlist tab. It preserves the previous
// tab's selection and does not change playback.
func (m *Model) switchTab(index int) tea.Cmd {
	if index < 0 || index >= tabCount || index == m.activeTab {
		return nil
	}

	m.tabs[m.activeTab].selected = m.playlistSelected
	m.tabs[m.activeTab].offset = m.playlistOffset
	m.tabs[m.activeTab].filter = m.playlistFilter
	m.activeTab = index
	m.queue = m.tabs[index].queue
	m.playlistSelected = m.tabs[index].selected
	m.playlistOffset = m.tabs[index].offset
	m.playlistFilter = m.tabs[index].filter
	m.playlistSearch = m.playlistFilter
	m.playlistSearching = false
	m.clampPlaylist()

	if count := m.queue.Len(); count == 0 {
		m.setStatusOK(fmt.Sprintf("tab %d: empty", index))
	} else {
		m.setStatusOK(fmt.Sprintf("tab %d: %d item(s)", index, count))
	}
	return m.probeItems(index)
}

// queueCurrentIndex returns the index of q's current item, or 0 when there is
// no current item.
func queueCurrentIndex(q *queue.Queue) int {
	current, ok := q.Current()
	if !ok {
		return 0
	}
	for index, item := range q.Snapshot().Items {
		if item.ID == current.ID {
			return index
		}
	}
	return 0
}

// playlistLines renders the playlist pane's title and rows. Every returned line
// is exactly width cells once styled.
func (m *Model) playlistLines(width, height int) []string {
	lines := make([]string, height)
	if height == 0 {
		return lines
	}

	lines[0] = m.playlistTitle(width)

	blank := strings.Repeat(" ", max(width, 0))
	for i := 1; i < height; i++ {
		lines[i] = blank
	}

	nameRows := 0
	if name := m.tabName(m.activeTab); name != "" && height > 1 {
		nameRows = 1
		lines[1] = m.styles.TabName.Render(fitPlain(name, width))
	}

	body := height - 1 - nameRows
	if body <= 0 {
		return lines
	}

	items := m.queue.Snapshot().Items
	if len(items) == 0 {
		empty := fmt.Sprintf("Tab %d is empty", m.activeTab)
		lines[1+nameRows] = m.styles.Dim.Render(fitPlain(empty, width))
		return lines
	}

	visible := m.playlistVisibleItems()
	if len(visible) == 0 {
		lines[1+nameRows] = m.styles.Dim.Render(fitPlain("No matches", width))
		return lines
	}

	selected, offset := m.playlistBounds(len(visible), body)
	m.playlistSelected = selected
	m.playlistOffset = offset

	for row := 0; row < body; row++ {
		index := offset + row
		if index >= len(visible) {
			break
		}
		item := visible[index].Item
		current := m.nowPlaying(item.ID)
		plain := playlistRow(item, current, width, m.romanizeTags)
		style := m.styles.Fg
		if current {
			style = m.styles.Playing
		}
		if m.focus == PanePlaylist && index == selected {
			style = m.styles.Selection
		}
		lines[row+1+nameRows] = style.Render(plain)
	}
	return lines
}

// playlistVisibleItem pairs a queue item with its unfiltered queue index so
// actions can map filtered rows back to the queue.
type playlistVisibleItem struct {
	Item  queue.Item
	Index int
}

// playlistVisibleItems applies the case-insensitive substring filter to the
// active queue without disturbing queue order.
func (m *Model) playlistVisibleItems() []playlistVisibleItem {
	return m.playlistVisibleItemsFor(m.activeTab)
}

// playlistVisibleItemsFor applies a tab's view filter to its queue.
func (m *Model) playlistVisibleItemsFor(tab int) []playlistVisibleItem {
	if tab < 0 || tab >= tabCount {
		return nil
	}
	items := m.tabs[tab].queue.Snapshot().Items
	filter := m.tabs[tab].filter
	if tab == m.activeTab {
		filter = m.playlistFilter
	}
	if filter == "" {
		visible := make([]playlistVisibleItem, len(items))
		for index, item := range items {
			visible[index] = playlistVisibleItem{Item: item, Index: index}
		}
		return visible
	}
	needle := strings.ToLower(filter)
	visible := make([]playlistVisibleItem, 0, len(items))
	for index, item := range items {
		if strings.Contains(strings.ToLower(displayTitle(item)), needle) ||
			strings.Contains(strings.ToLower(displayTitleFor(item, true)), needle) {
			visible = append(visible, playlistVisibleItem{Item: item, Index: index})
		}
	}
	return visible
}

// playlistVisibleIndexForID returns id's row in tab's filtered view, or -1.
func (m *Model) playlistVisibleIndexForID(tab int, id uint64) int {
	for index, visible := range m.playlistVisibleItemsFor(tab) {
		if visible.Item.ID == id {
			return index
		}
	}
	return -1
}

// clearPlaylistFilter removes the active filter and search input.
func (m *Model) clearPlaylistFilter() {
	m.playlistFilter = ""
	m.playlistSearch = ""
	m.playlistSearching = false
	if m.activeTab >= 0 && m.activeTab < tabCount {
		m.tabs[m.activeTab].filter = ""
	}
}

// playlistTitle renders the tab strip with the active filter on the right.
func (m *Model) playlistTitle(width int) string {
	suffix := ""
	switch {
	case m.playlistSearching:
		suffix = "  /" + m.playlistSearch
	case m.playlistFilter != "":
		suffix = "  [" + m.playlistFilter + "]"
	}
	if suffix == "" {
		return m.tabStrip(width)
	}
	suffixWidth := ansi.StringWidth(suffix)
	if suffixWidth >= width {
		return truncatePlain(suffix, width)
	}
	return m.tabStrip(width-suffixWidth) + suffix
}

// tabStrip renders the ten fixed playlist tabs. The active tab is bracketed,
// the sounding tab carries the playing marker, and empty tabs are dimmed. The
// result is width cells wide.
func (m *Model) tabStrip(width int) string {
	if width <= 0 {
		return ""
	}

	var b strings.Builder
	used := 0
	for i := 0; i < tabCount; i++ {
		label := strconv.Itoa(i)
		if i == m.playbackTab {
			label += playingMarker
		}
		if i == m.activeTab {
			label = "[" + label + "]"
		}

		cellWidth := ansi.StringWidth(label)
		if i > 0 {
			cellWidth++
		}
		if used+cellWidth > width {
			break
		}
		if i > 0 {
			b.WriteByte(' ')
			used++
		}

		style := m.styles.Fg
		if m.tabs[i].queue.Len() == 0 {
			style = m.styles.Dim
		}
		if i == m.playbackTab {
			style = m.styles.Playing
		}
		if i == m.activeTab {
			if m.focus == PanePlaylist {
				style = m.styles.Selection
			} else {
				style = m.styles.PaneFocus
			}
		}

		b.WriteString(style.Render(label))
		used += ansi.StringWidth(label)
	}

	if used < width {
		b.WriteString(strings.Repeat(" ", width-used))
	}
	return b.String()
}

// playlistRow formats one row: current marker, track number, title/artist, and
// a right-aligned duration. The result is exactly width cells of plain text.
func playlistRow(item queue.Item, current bool, width int, romanize bool) string {
	if width <= 0 {
		return ""
	}

	marker := "  "
	if current {
		marker = playingMarker + " "
	}

	label := ""
	if item.TrackNo > 0 {
		label = fmt.Sprintf("%02d. ", item.TrackNo)
	}

	title := displayTitleFor(item, romanize)
	left := marker + label + title

	right := "--:--"
	if item.Duration > 0 {
		right = formatDuration(item.Duration)
	}
	rightWidth := ansi.StringWidth(right)
	if rightWidth >= width {
		return truncatePlain(right, width)
	}

	leftWidth := width - rightWidth - 1
	if leftWidth <= 0 {
		return strings.Repeat(" ", width-rightWidth) + right
	}
	return fitPlain(left, leftWidth) + " " + right
}

// displayTitle returns a one-line title with an optional artist suffix.
func displayTitle(item queue.Item) string {
	title := item.Title
	if title == "" {
		base := filepath.Base(item.Path)
		title = strings.TrimSuffix(base, filepath.Ext(base))
	}
	if title == "" {
		title = "unknown"
	}
	if item.Artist != "" {
		return title + " — " + item.Artist
	}
	return title
}

// displayTitleFor returns displayTitle with tag fields optionally romanized.
// Romanization happens before the filename fallback, so filenames stay as they
// are when a queue item has no title.
func displayTitleFor(item queue.Item, romanize bool) string {
	if romanize {
		item.Title = romanizeKana(item.Title)
		item.Artist = romanizeKana(item.Artist)
	}
	return displayTitle(item)
}

// selectedPlaylistItem returns the item under the active tab's selection.
func (m *Model) selectedPlaylistItem() (queue.Item, bool) {
	return m.selectedPlaylistItemFor(m.activeTab)
}

// selectedPlaylistItemFor returns the item under tab's selection.
func (m *Model) selectedPlaylistItemFor(tab int) (queue.Item, bool) {
	visible := m.playlistVisibleItemsFor(tab)
	if len(visible) == 0 {
		return queue.Item{}, false
	}
	index, _ := m.tabSelection(tab)
	if index < 0 {
		index = 0
	}
	if index >= len(visible) {
		index = len(visible) - 1
	}
	return visible[index].Item, true
}

// selectCurrent moves the playlist selection to the current item.
func (m *Model) selectCurrent() {
	current, ok := m.queue.Current()
	if !ok {
		m.playlistSelected = 0
		m.playlistOffset = 0
		return
	}
	index := m.playlistVisibleIndexForID(m.activeTab, current.ID)
	if index < 0 && m.playlistFilter != "" {
		// The filter hides the sounding item; reveal it rather than selecting
		// a different row.
		m.clearPlaylistFilter()
		index = m.playlistVisibleIndexForID(m.activeTab, current.ID)
	}
	if index >= 0 {
		m.playlistSelected = index
	}
	m.clampPlaylist()
}

// followSelection applies the active tab's selection-follow rule.
func (m *Model) followSelection(previous, selected queue.Item, hadPrevious, hadSelected bool) {
	m.followSelectionFor(m.activeTab, previous, selected, hadPrevious, hadSelected)
}

// followSelectionFor moves tab's selection to the new current item only when
// it was on the previous current item.
func (m *Model) followSelectionFor(tab int, previous, selected queue.Item, hadPrevious, hadSelected bool) {
	if tab < 0 || tab >= tabCount {
		return
	}
	if hadPrevious && hadSelected && previous.ID == selected.ID {
		q := m.tabs[tab].queue
		if current, ok := q.Current(); ok {
			if index := m.playlistVisibleIndexForID(tab, current.ID); index >= 0 {
				_, offset := m.tabSelection(tab)
				m.setTabSelection(tab, index, offset)
			}
		}
	}
	m.clampTabSelection(tab)
}

// movePlaylistSelection moves the selection by delta and keeps it visible.
func (m *Model) movePlaylistSelection(delta int) {
	count := len(m.playlistVisibleItems())
	if count == 0 {
		m.clampPlaylist()
		return
	}
	m.playlistSelected += delta
	m.clampPlaylist()
}

// selectPlaylistFirst and selectPlaylistLast jump within the filtered view.
func (m *Model) selectPlaylistFirst() {
	m.playlistSelected = 0
	m.playlistOffset = 0
	m.clampPlaylist()
}

func (m *Model) selectPlaylistLast() {
	m.playlistSelected = max(len(m.playlistVisibleItems())-1, 0)
	m.playlistOffset = m.playlistSelected
	m.clampPlaylist()
}

// playItem queues a Play request for tab. The sounding tab changes only when
// the Play result confirms that the new stream started. Play opens a decoder
// and may block, so it never runs inside Update.
func (m *Model) playItem(tab int, item queue.Item, status string) tea.Cmd {
	m.clearPreview()
	return m.requestTransport(transportAction{
		kind:   transportPlay,
		tab:    tab,
		item:   item,
		status: status,
	})
}

// transportTab returns the tab that next/previous should target: the sounding
// tab while one is active, otherwise the visible tab.
func (m *Model) transportTab() int {
	if m.playbackTab >= 0 && m.playbackTab < tabCount {
		return m.playbackTab
	}
	return m.activeTab
}

// activeOwnsPlayback reports whether clearing or removing from the visible tab
// should stop the stream. With no sounding tab there is nothing else to
// protect, so the legacy stop behavior applies.
func (m *Model) activeOwnsPlayback() bool {
	return m.playbackTab < 0 || m.playbackTab == m.activeTab
}

// requestTransport serializes playback-changing operations. While one is in
// flight, the latest new request is kept as the single pending action (Stop
// replaces any pending Play/Seek). A request made while idle becomes a command
// immediately. The returned command must run outside Update.
func (m *Model) requestTransport(action transportAction) tea.Cmd {
	if m.player == nil {
		return nil
	}
	m.transportSeq++
	action.seq = m.transportSeq
	if m.transportBusy {
		if m.pendingTransport != nil && m.pendingTransport.preview && !action.preview {
			// The preview Play never reached the player. Drop the preview
			// state with it so a following Seek/Stop cannot leave the header
			// claiming a preview owns the queue's stream.
			m.clearPreview()
		}
		m.pendingTransport = &action
		return nil
	}
	m.transportBusy = true
	return m.dispatchTransport(action)
}

// dispatchTransport returns the command for one action. The caller has already
// marked the transport busy.
func (m *Model) dispatchTransport(action transportAction) tea.Cmd {
	player := m.player
	return func() tea.Msg {
		result := transportResultMsg{
			seq:    action.seq,
			kind:   action.kind,
			tab:    action.tab,
			status: action.status,
			delta:  action.delta,
		}
		switch action.kind {
		case transportPlay:
			result.err = player.Play(action.item)
			if result.err == nil && !action.preview {
				result.generation = player.Status().Generation
			}
		case transportSeek:
			result.err = player.SeekBy(action.delta)
			if result.err == nil {
				result.generation = player.Status().Generation
			}
		case transportStop:
			player.Stop()
		}
		return result
	}
}

// handleTransportAction dispatches actions that work from either pane.
func (m *Model) handleTransportAction(action Action) (tea.Cmd, bool) {
	switch action {
	case ActionPause:
		return m.actionPause(), true
	case ActionStop:
		return m.actionStop(), true
	case ActionNext:
		return m.actionNext(), true
	case ActionPrevious:
		return m.actionPrevious(), true
	case ActionSeekBack:
		return m.actionSeek(-5 * time.Second), true
	case ActionSeekForward:
		return m.actionSeek(5 * time.Second), true
	case ActionVolumeUp:
		m.changeVolume(5)
		return nil, true
	case ActionVolumeDown:
		m.changeVolume(-5)
		return nil, true
	case ActionMute:
		m.toggleMute()
		return nil, true
	case ActionShuffle:
		return m.toggleShuffle(), true
	case ActionRepeat:
		return m.cycleRepeat(), true
	default:
		return nil, false
	}
}

// actionPause toggles a playing/paused player, or starts the current item when
// playback is stopped.
func (m *Model) actionPause() tea.Cmd {
	if m.player != nil {
		state := m.player.Status().State
		if state == player.StatePlaying || state == player.StatePaused {
			m.player.TogglePause()
			m.refresh()
			if m.status.State == player.StatePaused {
				m.setStatusOK("paused")
			} else {
				m.setStatusOK("playing")
			}
			return nil
		}
	}

	item, ok := m.queue.Current()
	if !ok || m.player == nil {
		m.setStatusOK("nothing to play")
		return nil
	}
	return m.playItem(m.activeTab, item, "playing "+displayTitle(item))
}

// actionStop stops playback. The status is immediate; the actual Stop is
// serialized behind any Play already in flight.
func (m *Model) actionStop() tea.Cmd {
	m.setStatusOK("stopped")
	if m.player == nil {
		m.clearPreview()
		m.playbackTab = -1
		m.playbackGen = 0
		return nil
	}
	return m.stopPlayback()
}

// actionNext advances the sounding queue and plays the next item. Next and
// previous are ignored while a one-off preview owns playback.
func (m *Model) actionNext() tea.Cmd {
	if m.previewActive {
		return nil
	}
	tab := m.transportTab()
	q := m.tabs[tab].queue
	previous, hadPrevious := q.Current()
	selected, hadSelected := m.selectedPlaylistItemFor(tab)
	item, ok := q.Next(false)
	if !ok {
		m.clampTabSelection(tab)
		m.setStatusOK(m.queueEndStatus(tab, "end of queue"))
		return nil
	}
	m.bumpQueueEpoch()
	m.followSelectionFor(tab, previous, selected, hadPrevious, hadSelected)
	return tea.Batch(m.playItem(tab, item, "playing "+displayTitle(item)), m.saveQueue())
}

// actionPrevious moves back in the sounding queue and plays the previous item.
func (m *Model) actionPrevious() tea.Cmd {
	if m.previewActive {
		return nil
	}
	tab := m.transportTab()
	q := m.tabs[tab].queue
	previous, hadPrevious := q.Current()
	selected, hadSelected := m.selectedPlaylistItemFor(tab)
	item, ok := q.Prev()
	if !ok {
		m.clampTabSelection(tab)
		m.setStatusOK(m.queueEndStatus(tab, "start of queue"))
		return nil
	}
	m.bumpQueueEpoch()
	m.followSelectionFor(tab, previous, selected, hadPrevious, hadSelected)
	return tea.Batch(m.playItem(tab, item, "playing "+displayTitle(item)), m.saveQueue())
}

// queueEndStatus names the tab for queue-boundary messages when it is not the
// visible one.
func (m *Model) queueEndStatus(tab int, message string) string {
	if tab == m.activeTab {
		return message
	}
	return fmt.Sprintf("tab %d: %s", tab, message)
}

// actionSeek queues a seek by delta.
func (m *Model) actionSeek(delta time.Duration) tea.Cmd {
	return m.requestTransport(transportAction{kind: transportSeek, delta: delta})
}

// changeVolume moves the volume by delta within 0..100.
func (m *Model) changeVolume(delta int) {
	if m.player == nil {
		return
	}
	m.setVolume(min(max(m.volume()+delta, 0), 100))
}

// setVolume applies a volume, updates the cached status, and reports it.
func (m *Model) setVolume(volume int) {
	if m.player != nil {
		m.player.SetVolume(volume)
	}
	m.status.Volume = volume
	if volume > 0 {
		m.lastVolume = volume
		m.setStatusOK(fmt.Sprintf("vol %d", volume))
		return
	}
	m.setStatusOK("muted")
}

// toggleMute switches between zero and the last non-zero volume.
func (m *Model) toggleMute() {
	if m.player == nil {
		return
	}
	if volume := m.volume(); volume != 0 {
		m.lastVolume = volume
		m.setVolume(0)
		return
	}
	volume := m.lastVolume
	if volume <= 0 {
		volume = m.cfg.Volume
	}
	if volume <= 0 {
		volume = 70
	}
	m.setVolume(min(volume, 100))
}

// toggleShuffle flips shuffle playback and persists the queue.
func (m *Model) toggleShuffle() tea.Cmd {
	enabled := !m.queue.Snapshot().Shuffle
	m.queue.SetShuffle(enabled)
	// Shuffle/repeat do not replace items or the current item, so they do not
	// invalidate a pending startup restore. saveQueue no-ops until the restore
	// finishes, which lets the successful restore decide what to persist.
	if enabled {
		m.setStatusOK("shuffle on")
	} else {
		m.setStatusOK("shuffle off")
	}
	return m.saveQueue()
}

// cycleRepeat advances the repeat mode and persists the queue.
func (m *Model) cycleRepeat() tea.Cmd {
	mode := m.queue.CycleRepeat()
	// Like shuffle, repeat is a setting change rather than a queue mutation.
	switch mode {
	case queue.RepeatAll:
		m.setStatusOK("repeat all")
	case queue.RepeatOne:
		m.setStatusOK("repeat one")
	default:
		m.setStatusOK("repeat off")
	}
	return m.saveQueue()
}

// handlePlaylistAction dispatches actions available while the playlist pane is
// focused.
func (m *Model) handlePlaylistAction(action Action) tea.Cmd {
	switch action {
	case ActionOpen:
		return m.playlistOpen()
	case ActionRemove:
		return m.playlistRemove()
	case ActionMoveUp:
		return m.playlistMove(-1)
	case ActionMoveDown:
		return m.playlistMove(1)
	case ActionClear:
		return m.requestClear()
	case ActionInfo:
		return m.openPlaylistInfo()
	case ActionGotoPlaying:
		return m.gotoPlaying()
	case ActionUp:
		m.movePlaylistSelection(-1)
	case ActionDown:
		m.movePlaylistSelection(1)
	case ActionPageUp:
		m.movePlaylistSelection(-m.playlistBodyRows())
	case ActionPageDown:
		m.movePlaylistSelection(m.playlistBodyRows())
	case ActionFirst:
		m.selectPlaylistFirst()
	case ActionLast:
		m.selectPlaylistLast()
	case ActionSearch:
		m.playlistSearching = true
		m.playlistSearch = m.playlistFilter
	}
	return nil
}

// handlePlaylistSearchKey captures editing keys while the playlist filter is
// active.
func (m *Model) handlePlaylistSearchKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	if key == "ctrl+c" {
		return m, tea.Quit
	}

	switch key {
	case "esc", "escape":
		m.clearPlaylistFilter()
		m.playlistSelected = 0
		m.playlistOffset = 0
		m.clampPlaylist()
		return m, nil
	case "enter":
		m.playlistSearching = false
		m.playlistFilter = m.playlistSearch
		m.clampPlaylist()
		return m, nil
	case "backspace":
		if m.playlistSearch != "" {
			runes := []rune(m.playlistSearch)
			m.playlistSearch = string(runes[:len(runes)-1])
		}
		m.playlistFilter = m.playlistSearch
		m.playlistSelected = 0
		m.playlistOffset = 0
		m.clampPlaylist()
		return m, nil
	}

	switch key {
	case "up":
		m.movePlaylistSelection(-1)
		return m, nil
	case "down":
		m.movePlaylistSelection(1)
		return m, nil
	case "pgup":
		m.movePlaylistSelection(-m.playlistBodyRows())
		return m, nil
	case "pgdown":
		m.movePlaylistSelection(m.playlistBodyRows())
		return m, nil
	case "home":
		m.selectPlaylistFirst()
		return m, nil
	case "end":
		m.selectPlaylistLast()
		return m, nil
	}

	if text, ok := printableKeyText(msg); ok {
		m.playlistSearch += text
		m.playlistFilter = m.playlistSearch
		m.playlistSelected = 0
		m.playlistOffset = 0
		m.clampPlaylist()
	}
	return m, nil
}

// gotoPlaying selects the sounding tab's current item, switching to that tab
// when it is not visible. With no sounding tab it selects the visible tab's
// current item.
func (m *Model) gotoPlaying() tea.Cmd {
	if m.playbackTab >= 0 && m.playbackTab < tabCount && m.playbackTab != m.activeTab {
		cmd := m.switchTab(m.playbackTab)
		m.selectCurrent()
		return cmd
	}
	m.selectCurrent()
	return nil
}

// playlistOpen makes the selected item current and plays it.
func (m *Model) playlistOpen() tea.Cmd {
	m.clampPlaylist()
	visible := m.playlistVisibleItems()
	if m.playlistSelected < 0 || m.playlistSelected >= len(visible) {
		m.setStatusOK("nothing to play")
		return nil
	}
	if !m.queue.SetCurrent(visible[m.playlistSelected].Index) {
		m.setStatusOK("nothing to play")
		return nil
	}
	m.bumpQueueEpoch()
	m.clampPlaylist()
	item, ok := m.queue.Current()
	if !ok {
		m.setStatusOK("nothing to play")
		return nil
	}
	return tea.Batch(m.playItem(m.activeTab, item, "playing "+displayTitle(item)), m.saveQueue())
}

// playlistRemove removes the selected item. Removing the current item stops
// playback; the queue selects the next (or previous) item.
func (m *Model) playlistRemove() tea.Cmd {
	m.clampPlaylist()
	visible := m.playlistVisibleItems()
	if m.playlistSelected < 0 || m.playlistSelected >= len(visible) {
		m.setStatusOK("nothing to remove")
		return nil
	}
	previous, hadPrevious := m.queue.Current()
	removed, ok := m.queue.Remove(visible[m.playlistSelected].Index)
	if !ok {
		m.setStatusOK("nothing to remove")
		return nil
	}
	m.bumpQueueEpoch()
	var stop tea.Cmd
	if hadPrevious && removed.ID == previous.ID && !m.previewActive && m.activeOwnsPlayback() {
		m.playbackTab = -1
		m.playbackGen = 0
		stop = m.requestTransport(transportAction{kind: transportStop})
	}
	m.clampPlaylist()
	m.setStatusOK("removed " + displayTitle(removed))
	if stop == nil {
		return m.saveQueue()
	}
	return tea.Batch(stop, m.saveQueue())
}

// playlistMove moves the selected item by direction (-1 up, +1 down).
func (m *Model) playlistMove(direction int) tea.Cmd {
	m.clampPlaylist()
	visible := m.playlistVisibleItems()
	target := m.playlistSelected + direction
	if m.playlistSelected < 0 || m.playlistSelected >= len(visible) ||
		target < 0 || target >= len(visible) {
		m.clampPlaylist()
		return nil
	}
	from := visible[m.playlistSelected].Index
	to := visible[target].Index
	if !m.queue.Move(from, to-from) {
		m.clampPlaylist()
		return nil
	}
	m.bumpQueueEpoch()
	m.playlistSelected = target
	m.clampPlaylist()
	return m.saveQueue()
}

// playlistClear empties the queue and stops playback. Task 13 wraps this in a
// confirmation prompt.
func (m *Model) playlistClear() tea.Cmd {
	m.queue.Clear()
	m.bumpQueueEpoch()
	var stop tea.Cmd
	if !m.previewActive && m.activeOwnsPlayback() {
		m.playbackTab = -1
		m.playbackGen = 0
		stop = m.requestTransport(transportAction{kind: transportStop})
	}
	m.playlistSelected = 0
	m.playlistOffset = 0
	m.clearPlaylistFilter()
	m.clearTabProbes(m.activeTab)
	m.setStatusOK("queue cleared")
	if stop == nil {
		return m.saveQueue()
	}
	return tea.Batch(stop, m.saveQueue())
}

// bumpQueueEpoch records a user/browser queue mutation so a late restore is
// ignored instead of clobbering the newer queue. It also clears restorePending:
// the in-memory queue is now intentional user state and must be saved even if
// the startup restore never succeeds.
func (m *Model) bumpQueueEpoch() {
	m.queueEpoch++
	m.restorePending = false
}

// resultGeneration returns the stream generation captured by the transport
// command, falling back to the cached status for test doubles that do not
// populate it.
func (m *Model) resultGeneration(msg transportResultMsg) uint64 {
	if msg.generation != 0 {
		return msg.generation
	}
	return m.status.Generation
}

// applyTransportResult applies the outcome of one serialized transport
// operation and then starts the pending request, if any. Status and cached
// player state are only refreshed when this result belongs to the latest
// request.
func (m *Model) applyTransportResult(msg transportResultMsg) tea.Cmd {
	m.transportBusy = false

	if msg.seq == m.transportSeq {
		switch {
		case msg.err != nil:
			if msg.kind == transportPlay {
				m.clearPreview()
				m.playbackTab = -1
				m.playbackGen = 0
			}
			switch msg.kind {
			case transportSeek:
				// SeekBy stops the old stream before opening the new one, so a
				// failure leaves no queue owning playback.
				m.playbackTab = -1
				m.playbackGen = 0
				m.setStatusError("seek: " + msg.err.Error())
			default:
				m.setStatusError("play: " + msg.err.Error())
			}
		default:
			m.refresh()
			switch msg.kind {
			case transportSeek:
				m.playbackGen = m.resultGeneration(msg)
				m.setStatusOK(fmt.Sprintf("seek %+ds", int(msg.delta/time.Second)))
			case transportStop:
				m.playbackTab = -1
				m.playbackGen = 0
				m.setStatusOK("stopped")
			default:
				if msg.tab >= 0 && msg.tab < tabCount {
					m.playbackTab = msg.tab
					m.playbackGen = m.resultGeneration(msg)
				}
				status := msg.status
				if status == "" {
					status = "playing"
				}
				m.setStatusOK(status)
			}
		}
	}

	if pending := m.pendingTransport; pending != nil {
		m.pendingTransport = nil
		m.transportBusy = true
		return m.dispatchTransport(*pending)
	}
	return nil
}

// saveQueue persists the current queue with single-flight coalescing. A
// mutation while a save is in flight marks the queue dirty so the latest
// snapshot is written afterwards.
func (m *Model) saveQueue() tea.Cmd {
	if m.store == nil {
		return nil
	}
	// While the startup restore is pending the in-memory queue is not
	// authoritative. Do not write (not even an empty queue); the successful
	// restore path will save if it pruned items.
	if m.restorePending {
		if m.saving {
			m.saveDirty = true
		}
		return nil
	}
	if m.saving {
		m.saveDirty = true
		return nil
	}
	m.saving = true
	active, tabs := m.stateSnapshot()
	store := m.store
	return func() tea.Msg {
		m.saveMu.Lock()
		defer m.saveMu.Unlock()
		if m.flushed {
			// An exit-time flush has already persisted the newest snapshot;
			// this older async save must not overwrite it.
			return queueSavedMsg{}
		}
		return queueSavedMsg{err: store.SaveTabs(active, tabs)}
	}
}

// stateSnapshot copies every tab, its name, and the active index for
// persistence. Queue values are snapshotted on the UI goroutine because queues
// are not thread-safe.
func (m *Model) stateSnapshot() (int, []queue.TabSnapshot) {
	tabs := make([]queue.TabSnapshot, tabCount)
	for i := range m.tabs {
		tabs[i] = queue.TabSnapshot{
			Name:     m.tabs[i].name,
			Snapshot: m.tabs[i].queue.Snapshot(),
		}
	}
	return m.activeTab, tabs
}

// FlushQueue synchronously saves the latest queue snapshot. It shares saveMu
// with the asynchronous save commands, so it waits for any save already in
// flight and then writes the current state. Saves that have not started yet
// are skipped afterwards, so an older in-flight snapshot can never overwrite
// the exit-time save. A nil store is a no-op.
func (m *Model) FlushQueue() error {
	if m.store == nil {
		return nil
	}
	// The startup restore is asynchronous. Until it lands (or the user changes
	// the queue), the in-memory queue is not authoritative and saving it would
	// destroy a valid persisted queue on an immediate exit or Run error.
	if m.restorePending {
		return nil
	}
	active, tabs := m.stateSnapshot()
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	m.flushed = true
	return m.store.SaveTabs(active, tabs)
}

// QueueSnapshot returns a copy of the current queue state.
func (m *Model) QueueSnapshot() queue.Snapshot {
	return m.queue.Snapshot()
}

// applyQueueSaved finishes one save and starts the coalesced follow-up.
func (m *Model) applyQueueSaved(msg queueSavedMsg) tea.Cmd {
	m.saving = false
	if msg.err != nil {
		m.setStatusError("save: " + msg.err.Error())
	}
	if m.saveDirty {
		m.saveDirty = false
		return m.saveQueue()
	}
	return nil
}

// afterQueueChange schedules metadata probes and a coalesced, single-flight
// save after the queue contents changed.
func (m *Model) afterQueueChange() tea.Cmd {
	return tea.Batch(m.probeItems(m.activeTab), m.saveQueue())
}

// needsProbe reports whether a plain audio item lacks a duration or usable
// title. CUE tracks are never probed because their metadata comes from the cue
// sheet.
func (m *Model) needsProbe(item queue.Item) bool {
	if item.CuePath != "" || item.Path == "" {
		return false
	}
	if item.Duration <= 0 {
		return true
	}
	return !usableTitle(item)
}

// usableTitle reports whether the title is more than a filename fallback.
func usableTitle(item queue.Item) bool {
	if strings.TrimSpace(item.Title) == "" {
		return false
	}
	base := strings.TrimSuffix(filepath.Base(item.Path), filepath.Ext(item.Path))
	return item.Title != base
}

// probeItems starts one asynchronous probe per eligible item in tab. Probes
// already in flight for the same tab and item are skipped so a mutation cannot
// schedule the same probe twice.
func (m *Model) probeItems(tab int) tea.Cmd {
	if m.prober == nil || tab < 0 || tab >= tabCount {
		return nil
	}
	if m.probing == nil {
		m.probing = make(map[probeKey]string)
	}
	if m.probeSem == nil {
		m.probeSem = make(chan struct{}, probeConcurrency)
	}

	var cmds []tea.Cmd
	for _, item := range m.tabs[tab].queue.Snapshot().Items {
		key := probeKey{tab: tab, id: item.ID}
		if _, inFlight := m.probing[key]; inFlight || !m.needsProbe(item) {
			continue
		}
		m.probing[key] = item.Path
		id, path, prober, sem := item.ID, item.Path, m.prober, m.probeSem
		cmds = append(cmds, func() tea.Msg {
			sem <- struct{}{}
			defer func() { <-sem }()
			info, err := prober.Probe(context.Background(), path)
			return queueMetadataMsg{tab: tab, id: id, path: path, info: info, err: err}
		})
	}
	return tea.Batch(cmds...)
}

// clearTabProbes forgets in-flight probes for one tab after its queue is
// replaced or cleared.
func (m *Model) clearTabProbes(tab int) {
	for key := range m.probing {
		if key.tab == tab {
			delete(m.probing, key)
		}
	}
}

// applyQueueMetadata applies non-zero probed fields to the item with the given
// tab and ID. Results for removed, replaced, reused, or CUE items are ignored.
func (m *Model) applyQueueMetadata(msg queueMetadataMsg) tea.Cmd {
	key := probeKey{tab: msg.tab, id: msg.id}
	// Clear the in-flight marker only when it still belongs to this probe;
	// restore can reuse an ID for a different item.
	if path, ok := m.probing[key]; ok && path == msg.path {
		delete(m.probing, key)
	}
	if msg.err != nil || msg.tab < 0 || msg.tab >= tabCount {
		return nil
	}

	q := m.tabs[msg.tab].queue
	found := false
	for _, item := range q.Snapshot().Items {
		if item.ID == msg.id && item.Path == msg.path && item.CuePath == "" {
			found = true
			break
		}
	}
	if !found {
		return nil
	}

	info := msg.info
	changed := false
	q.Update(msg.id, func(item *queue.Item) {
		if info.Title != "" && item.Title != info.Title {
			item.Title = info.Title
			changed = true
		}
		if info.Artist != "" && item.Artist != info.Artist {
			item.Artist = info.Artist
			changed = true
		}
		if info.Album != "" && item.Album != info.Album {
			item.Album = info.Album
			changed = true
		}
		if info.TrackNo != 0 && item.TrackNo != info.TrackNo {
			item.TrackNo = info.TrackNo
			changed = true
		}
		if info.Duration != 0 && item.Duration != info.Duration {
			item.Duration = info.Duration
			changed = true
		}
	})
	if !changed {
		return nil
	}
	return m.saveQueue()
}

// restoreCmd loads the persisted queue asynchronously. The captured epoch lets
// the result be dropped when the user changed the queue while it was loading.
func (m *Model) restoreCmd() tea.Cmd {
	if m.store == nil {
		return nil
	}
	store := m.store
	epoch := m.queueEpoch
	return func() tea.Msg {
		active, tabs, skipped, err := store.LoadTabs()
		return queueRestoredMsg{active: active, tabs: tabs, skipped: skipped, err: err, epoch: epoch}
	}
}

// applyQueueRestored installs every loaded tab, selects the active tab's
// current item, and schedules probes and a save when items were pruned.
func (m *Model) applyQueueRestored(msg queueRestoredMsg) tea.Cmd {
	if msg.epoch != m.queueEpoch {
		m.setStatusOK("queue changed; restore skipped")
		return nil
	}
	if msg.err != nil {
		m.setStatusError("restore: " + msg.err.Error())
		return nil
	}
	if len(msg.tabs) > tabCount {
		m.setStatusError(fmt.Sprintf("restore: %d tabs exceeds maximum %d", len(msg.tabs), tabCount))
		return nil
	}

	// Validate all tabs into fresh queues before installing any of them. A bad
	// snapshot must not leave a half-restored model.
	restored := make([]*queue.Queue, tabCount)
	names := make([]string, tabCount)
	items := 0
	nonEmpty := 0
	for i := 0; i < tabCount; i++ {
		snapshot := queue.Snapshot{Items: []queue.Item{}, Current: -1}
		if i < len(msg.tabs) {
			snapshot = msg.tabs[i].Snapshot
			names[i] = strings.TrimSpace(oneLine(msg.tabs[i].Name))
		}
		q := queue.New()
		if err := q.Restore(snapshot); err != nil {
			m.setStatusError(fmt.Sprintf("restore tab %d: %v", i, err))
			return nil
		}
		restored[i] = q
		items += q.Len()
		if q.Len() > 0 {
			nonEmpty++
		}
	}

	for i := range m.tabs {
		m.tabs[i].queue = restored[i]
		m.tabs[i].name = names[i]
		m.tabs[i].selected = queueCurrentIndex(restored[i])
		m.tabs[i].offset = m.tabs[i].selected
		m.tabs[i].filter = ""
	}
	m.playlistFilter = ""
	m.playlistSearch = ""
	m.playlistSearching = false
	m.activeTab = msg.active
	if m.activeTab < 0 || m.activeTab >= tabCount {
		m.activeTab = 0
	}
	m.queue = m.tabs[m.activeTab].queue
	m.playlistSelected = m.tabs[m.activeTab].selected
	m.playlistOffset = m.tabs[m.activeTab].offset
	m.playbackTab = -1
	m.playbackGen = 0
	m.restorePending = false
	m.probing = make(map[probeKey]string)
	m.clampPlaylist()

	status := fmt.Sprintf("restored %d item(s) in %d tab(s)", items, nonEmpty)
	if msg.skipped > 0 {
		status += fmt.Sprintf(", skipped %d", msg.skipped)
	}
	m.setStatusOK(status)

	var cmds []tea.Cmd
	if msg.skipped > 0 {
		cmds = append(cmds, m.saveQueue())
	}
	cmds = append(cmds, m.probeItems(m.activeTab))
	return tea.Batch(cmds...)
}

// waitForPlayerEvent subscribes to the next player event. A nil player or a nil
// channel yields no command.
func (m *Model) waitForPlayerEvent() tea.Cmd {
	if m.player == nil {
		return nil
	}
	events := m.player.Events()
	if events == nil {
		return nil
	}
	return func() tea.Msg {
		event, ok := <-events
		return playerEventMsg{event: event, ok: ok}
	}
}

// handlePlayerEvent advances the sounding queue on a finished stream and
// reports errors. It never advances for anything else.
func (m *Model) handlePlayerEvent(msg playerEventMsg) tea.Cmd {
	if !msg.ok {
		return nil
	}
	if cmd, handled := m.handlePreviewEvent(msg); handled {
		return cmd
	}
	// A user transport request is replacing the stream. Ignore terminal events
	// from the old stream so auto-advance cannot race a pending Play/Seek/Stop.
	if m.transportBusy || m.pendingTransport != nil {
		return nil
	}
	// Match against the sounding tab, not the visible one. Item IDs restart at
	// 1 in every queue, so comparing against the visible tab could consume an
	// event that belongs elsewhere.
	tab := m.playbackTab
	if tab < 0 || tab >= tabCount {
		return nil
	}
	// A stale event from a replaced stream must not advance the new stream even
	// when both use the same item ID. Generation 0 is used by test doubles and
	// legacy events, which fall back to item-ID matching.
	if m.playbackGen != 0 && msg.event.Generation != 0 && msg.event.Generation != m.playbackGen {
		return nil
	}
	q := m.tabs[tab].queue
	current, hasCurrent := q.Current()
	if !hasCurrent || msg.event.ItemID != current.ID {
		return nil
	}
	m.refresh()

	switch msg.event.Type {
	case player.EventFinished:
		previous, hadPrevious := q.Current()
		selected, hadSelected := m.selectedPlaylistItemFor(tab)
		item, ok := q.Next(true)
		if !ok {
			m.playbackTab = -1
			m.playbackGen = 0
			m.clampTabSelection(tab)
			m.setStatusOK(m.queueEndStatus(tab, "end of queue"))
			return nil
		}
		m.bumpQueueEpoch()
		m.followSelectionFor(tab, previous, selected, hadPrevious, hadSelected)
		return tea.Batch(m.playItem(tab, item, "playing "+displayTitle(item)), m.saveQueue())

	case player.EventError:
		err := msg.event.Err
		if err == nil {
			err = errors.New("playback error")
		}
		m.setStatusError(m.queueEndStatus(tab, "playback: "+err.Error()))
	}
	return nil
}
