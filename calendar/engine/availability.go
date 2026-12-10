// Copyright (c) 2019-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package engine

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/pkg/errors"

	"github.com/mattermost/mattermost-plugin-mscalendar/calendar/config"
	"github.com/mattermost/mattermost-plugin-mscalendar/calendar/engine/views"
	"github.com/mattermost/mattermost-plugin-mscalendar/calendar/remote"
	"github.com/mattermost/mattermost-plugin-mscalendar/calendar/store"
	"github.com/mattermost/mattermost-plugin-mscalendar/calendar/utils"
	"github.com/mattermost/mattermost-plugin-mscalendar/calendar/utils/bot"
)

const (
	calendarViewTimeWindowSize    = 10 * time.Minute
	StatusSyncJobInterval         = 5 * time.Minute
	upcomingEventNotificationTime = 10 * time.Minute

	upcomingEventNotificationWindow = (StatusSyncJobInterval * 11) / 10 // 110% of the interval
	logTruncateMsg                  = "We've truncated the logs due to too many messages"
	logTruncateLimit                = 5

	defaultCustomStatusEmoji = "calendar"
	defaultCustomStatusText  = "In a meeting"
)

var (
	errNoUsersNeedToBeSynced = errors.New("no users need to be synced")
)

type StatusSyncJobSummary struct {
	NumberOfUsersFailedStatusChanged int
	NumberOfUsersStatusChanged       int
	NumberOfUsersProcessed           int
}

type Availability interface {
	GetCalendarViews(users []*store.User) ([]*remote.ViewCalendarResponse, error)
	Sync(mattermostUserID string) (string, *StatusSyncJobSummary, error)
	SyncAll() (string, *StatusSyncJobSummary, error)
}

func (m *mscalendar) Sync(mattermostUserID string) (string, *StatusSyncJobSummary, error) {
	user, err := m.Store.LoadUserFromIndex(mattermostUserID)
	if err != nil {
		return "", nil, err
	}

	userIndex := store.UserIndex{user}

	err = m.Filter(withSuperuserClient)
	if err != nil && !errors.Is(err, remote.ErrSuperUserClientNotSupported) {
		return "", &StatusSyncJobSummary{}, errors.Wrap(err, "not able to filter the super user client")
	}

	return m.syncUsers(userIndex, errors.Is(err, remote.ErrSuperUserClientNotSupported))
}

func (m *mscalendar) SyncAll() (string, *StatusSyncJobSummary, error) {
	userIndex, err := m.Store.LoadUserIndex()
	if err != nil {
		if err.Error() == "not found" {
			return "No users found in user index", &StatusSyncJobSummary{}, nil
		}
		return "", &StatusSyncJobSummary{}, errors.Wrap(err, "not able to load the users from user index")
	}

	err = m.Filter(withSuperuserClient)
	if err != nil && !errors.Is(err, remote.ErrSuperUserClientNotSupported) {
		return "", &StatusSyncJobSummary{}, errors.Wrap(err, "not able to filter the super user client")
	}

	result, jobSummary, err := m.syncUsers(userIndex, errors.Is(err, remote.ErrSuperUserClientNotSupported))
	if result != "" && err != nil {
		return result, jobSummary, nil
	}

	return result, jobSummary, err
}

// retrieveUsersToSync retrieves the users and their calendar data to sync up and send notifications
// The parameter fetchIndividually determines if the calendar data should be fetched while we loop the
// users (using individual credentials) or on a batch after the loop.
func (m *mscalendar) retrieveUsersToSync(userIndex store.UserIndex, syncJobSummary *StatusSyncJobSummary, fetchIndividually bool) ([]*store.User, []*remote.ViewCalendarResponse, error) {
	start := time.Now().UTC()
	end := time.Now().UTC().Add(calendarViewTimeWindowSize)

	numberOfLogs := 0
	users := []*store.User{}
	calendarViews := []*remote.ViewCalendarResponse{}
	for _, u := range userIndex {
		// TODO fetch users from kvstore in batches, and process in batches instead of all at once
		user, err := m.Store.LoadUser(u.MattermostUserID)
		if err != nil {
			syncJobSummary.NumberOfUsersFailedStatusChanged++
			if numberOfLogs < logTruncateLimit {
				m.Logger.Warnf("Not able to load user %s from user index. err=%v", u.MattermostUserID, err)
			} else if numberOfLogs == logTruncateLimit {
				m.Logger.Warnf(logTruncateMsg)
			}
			numberOfLogs++

			// In case of error in loading, skip this user and continue with the next user
			continue
		}

		// If user does not have the proper features enabled, just go to the next one
		if !(updatesStatus(user, m.statusRules()) || user.IsConfiguredForCustomStatusUpdates() || user.Settings.ReceiveReminders) {
			continue
		}

		if fetchIndividually {
			engine, err := m.FilterCopy(withActingUser(user.MattermostUserID))
			if err != nil {
				m.Logger.Warnf("Not able to enable active user %s from user index. err=%v", user.MattermostUserID, err)
				continue
			}

			calendarUser := newUserFromStoredUser(user)
			calendarEvents, err := engine.GetCalendarEvents(calendarUser, start, end, true)
			if err != nil {
				syncJobSummary.NumberOfUsersFailedStatusChanged++
				m.Logger.With(bot.LogContext{
					"user": u.MattermostUserID,
					"err":  err,
				}).Warnf("could not get calendar events")
				continue
			}

			calendarViews = append(calendarViews, calendarEvents)
		}

		users = append(users, user)
	}

	if len(users) == 0 {
		return users, calendarViews, errNoUsersNeedToBeSynced
	}

	if !fetchIndividually {
		var err error
		calendarViews, err = m.GetCalendarViews(users)
		if err != nil {
			return users, calendarViews, errors.Wrap(err, "not able to get calendar views for connected users")
		}
	}

	if len(calendarViews) == 0 {
		return users, calendarViews, fmt.Errorf("no calendar views found")
	}

	// Sort events for all fetched calendar views
	for _, view := range calendarViews {
		events := view.Events
		sort.Slice(events, func(i, j int) bool {
			return events[i].Start.Time().UnixMicro() < events[j].Start.Time().UnixMicro()
		})
	}

	return users, calendarViews, nil
}

func (m *mscalendar) syncUsers(userIndex store.UserIndex, fetchIndividually bool) (string, *StatusSyncJobSummary, error) {
	syncJobSummary := &StatusSyncJobSummary{}
	if len(userIndex) == 0 {
		return "No connected users found", syncJobSummary, nil
	}
	syncJobSummary.NumberOfUsersProcessed = len(userIndex)

	users, calendarViews, err := m.retrieveUsersToSync(userIndex, syncJobSummary, fetchIndividually)
	if err != nil {
		return err.Error(), syncJobSummary, errors.Wrapf(err, "error retrieving users to sync (individually=%v)", fetchIndividually)
	}

	m.deliverReminders(users, calendarViews, fetchIndividually)
	out, numberOfUsersStatusChanged, numberOfUsersFailedStatusChanged, err := m.setUserStatuses(users, calendarViews)
	if err != nil {
		return "", syncJobSummary, errors.Wrap(err, "error setting the user statuses")
	}

	syncJobSummary.NumberOfUsersFailedStatusChanged += numberOfUsersFailedStatusChanged
	syncJobSummary.NumberOfUsersStatusChanged = numberOfUsersStatusChanged

	return out, syncJobSummary, nil
}

func (m *mscalendar) deliverReminders(users []*store.User, calendarViews []*remote.ViewCalendarResponse, fetchIndividually bool) {
	numberOfLogs := 0
	toNotify := []*store.User{}
	for _, u := range users {
		if u.Settings.ReceiveReminders {
			toNotify = append(toNotify, u)
		}
	}
	if len(toNotify) == 0 {
		return
	}

	usersByRemoteID := map[string]*store.User{}
	for _, u := range toNotify {
		usersByRemoteID[u.Remote.ID] = u
	}

	for _, view := range calendarViews {
		user, ok := usersByRemoteID[view.RemoteUserID]
		if !ok {
			continue
		}
		if view.Error != nil {
			if numberOfLogs < logTruncateLimit {
				m.Logger.Warnf("Error getting availability for %s. err=%s", user.MattermostUserID, view.Error.Message)
			} else if numberOfLogs == logTruncateLimit {
				m.Logger.Warnf(logTruncateMsg)
			}
			numberOfLogs++
			continue
		}

		mattermostUserID := usersByRemoteID[view.RemoteUserID].MattermostUserID
		if fetchIndividually {
			engine, err := m.FilterCopy(withActingUser(user.MattermostUserID))
			if err != nil {
				m.Logger.With(bot.LogContext{"err": err}).Errorf("error getting engine for user")
				continue
			}
			engine.notifyUpcomingEvents(mattermostUserID, view.Events)
		} else {
			m.notifyUpcomingEvents(mattermostUserID, view.Events)
		}
	}
}

func (m *mscalendar) setUserStatuses(users []*store.User, calendarViews []*remote.ViewCalendarResponse) (string, int, int, error) {
	numberOfLogs, numberOfUserStatusChange, numberOfUserErrorInStatusChange := 0, 0, 0
	// The rules are read once, so that every user of this sync gets the same ones.
	rules := m.statusRules()

	toUpdate := []*store.User{}
	for _, u := range users {
		if updatesStatus(u, rules) || u.IsConfiguredForCustomStatusUpdates() {
			toUpdate = append(toUpdate, u)
		}
	}
	if len(toUpdate) == 0 {
		return "No users want their status updated", numberOfUserStatusChange, numberOfUserErrorInStatusChange, nil
	}

	mattermostUserIDs := []string{}
	usersByRemoteID := map[string]*store.User{}
	for _, u := range toUpdate {
		mattermostUserIDs = append(mattermostUserIDs, u.MattermostUserID)
		usersByRemoteID[u.Remote.ID] = u
	}

	statuses, appErr := m.PluginAPI.GetMattermostUserStatusesByIds(mattermostUserIDs)
	if appErr != nil {
		return "", numberOfUserStatusChange, numberOfUserErrorInStatusChange, errors.Wrap(appErr, "error in getting Mattermost user statuses for connected users")
	}
	statusMap := map[string]*model.Status{}
	for _, s := range statuses {
		statusMap[s.UserId] = s
	}

	var res string
	for _, view := range calendarViews {
		isStatusChanged := false
		user, ok := usersByRemoteID[view.RemoteUserID]
		if !ok {
			continue
		}
		if view.Error != nil {
			if numberOfLogs < logTruncateLimit {
				m.Logger.Warnf("Error getting availability for %s. err=%s", user.MattermostUserID, view.Error.Message)
			} else if numberOfLogs == logTruncateLimit {
				m.Logger.Warnf(logTruncateMsg)
			}
			numberOfLogs++
			numberOfUserErrorInStatusChange++
			continue
		}

		mattermostUserID := usersByRemoteID[view.RemoteUserID].MattermostUserID
		status, ok := statusMap[mattermostUserID]
		if !ok {
			continue
		}

		events := filterBusyAndAttendeeEvents(view.Events, rules)

		var err error
		coloredStatusChanged := false
		if updatesStatus(user, rules) {
			statusEvents := filterStatusChangingEvents(events, rules)
			switch {
			case user.IsConfiguredForStatusUpdates():
			case user.IsConfiguredForRuleStatusUpdates():
				// Only the events whose rule sets a status change it.
				statusEvents = filterRuleStatusEvents(statusEvents, rules)
			default:
				// The user turned status updates off during a busy period of the plugin: only end it.
				statusEvents = []*remote.Event{}
			}
			statusEvents = getMergedEvents(statusEvents, rules)
			res, isStatusChanged, err = m.setStatusFromCalendarView(user, status, statusEvents, rules)
			if err != nil {
				if numberOfLogs < logTruncateLimit {
					m.Logger.Warnf("Error setting user %s status. err=%v", user.MattermostUserID, err)
				} else if numberOfLogs == logTruncateLimit {
					m.Logger.Warnf(logTruncateMsg)
				}
				numberOfLogs++
				numberOfUserErrorInStatusChange++
			}
			if isStatusChanged {
				numberOfUserStatusChange++
			}
			coloredStatusChanged = isStatusChanged
		}

		if user.IsConfiguredForCustomStatusUpdates() {
			res, isStatusChanged, err = m.setCustomStatusFromCalendarView(user, getMergedEvents(events, rules), rules)
			if err != nil {
				if numberOfLogs < logTruncateLimit {
					m.Logger.Warnf("Error setting user %s custom status. err=%v", user.MattermostUserID, err)
				} else if numberOfLogs == logTruncateLimit {
					m.Logger.Warnf(logTruncateMsg)
				}
				numberOfLogs++
				numberOfUserErrorInStatusChange++
			}

			// Count each user once, whether the colored status, the custom status or both changed.
			if isStatusChanged && !coloredStatusChanged {
				numberOfUserStatusChange++
			}
		}
	}

	if res != "" {
		return res, numberOfUserStatusChange, numberOfUserErrorInStatusChange, nil
	}

	return utils.JSONBlock(calendarViews), numberOfUserStatusChange, numberOfUserErrorInStatusChange, nil
}

func (m *mscalendar) setCustomStatusFromCalendarView(user *store.User, events []*remote.Event, rules []config.StatusRule) (string, bool, error) {
	isStatusChanged := false
	if !user.IsConfiguredForCustomStatusUpdates() {
		return "User doesn't want to set custom status", isStatusChanged, nil
	}

	if len(events) == 0 {
		if user.IsCustomStatusSet {
			if err := m.PluginAPI.RemoveMattermostUserCustomStatus(user.MattermostUserID); err != nil {
				m.Logger.Warnf("Error removing user %s custom status. err=%v", user.MattermostUserID, err)
			}

			if err := m.Store.StoreUserCustomStatusUpdates(user.MattermostUserID, false); err != nil {
				return "", isStatusChanged, err
			}
		}

		return "No event present to set custom status", isStatusChanged, nil
	}

	currentUser, err := m.PluginAPI.GetMattermostUser(user.MattermostUserID)
	if err != nil {
		return "", isStatusChanged, err
	}

	currentCustomStatus := currentUser.GetCustomStatus()
	if isCustomStatusActive(currentCustomStatus) && !user.IsCustomStatusSet {
		return "User already has a custom status set, ignoring custom status change", isStatusChanged, nil
	}

	event := currentEvent(events, rules)
	emoji, text := customStatusForEvent(event, statusRuleOf(rules, event))
	if appErr := m.PluginAPI.UpdateMattermostUserCustomStatus(user.MattermostUserID, &model.CustomStatus{
		Emoji:     emoji,
		Text:      text,
		ExpiresAt: event.End.Time(),
		Duration:  "date_and_time",
	}); appErr != nil {
		return "", isStatusChanged, appErr
	}

	isStatusChanged = true
	if err := m.Store.StoreUserCustomStatusUpdates(user.MattermostUserID, true); err != nil {
		return "", isStatusChanged, err
	}

	return "", isStatusChanged, nil
}

func (m *mscalendar) setStatusFromCalendarView(user *store.User, status *model.Status, events []*remote.Event, rules []config.StatusRule) (string, bool, error) {
	isStatusChanged := false
	currentStatus := status.Status
	if !updatesStatus(user, rules) {
		return "No value set from options to update status", isStatusChanged, nil
	}

	if currentStatus == model.StatusOffline && !user.Settings.GetConfirmation {
		return "User offline and does not want status change confirmations. No status change", isStatusChanged, nil
	}

	current := currentEvent(events, rules)
	busyStatus := user.DefaultBusyStatus()
	if current != nil {
		busyStatus = busyStatusForEvent(user, statusRuleOf(rules, current))
	}

	if len(user.ActiveEvents) == 0 && len(events) == 0 {
		if user.BusyStatus != "" {
			// A busy status without active events is left over (e.g. a failed write): end the busy period,
			// so that the user is not kept in the sync and the stale status is not mistaken for the plugin's.
			if err := m.Store.ClearUserBusyPeriod(user.MattermostUserID); err != nil {
				return "", isStatusChanged, errors.Wrapf(err, "error in clearing the busy period of user %s", user.MattermostUserID)
			}
			user.LastStatus, user.BusyStatus = "", ""
		}
		return "No events in local or remote. No status change.", isStatusChanged, nil
	}

	if len(user.ActiveEvents) > 0 && len(events) == 0 {
		message := fmt.Sprintf("User is no longer busy in calendar, but is not set to busy (%s). No status change.", busyStatus)
		if user.IsPluginBusyStatus(currentStatus) {
			message = "User is no longer busy in calendar. Set status to online."
			if user.LastStatus != "" {
				message = fmt.Sprintf("User is no longer busy in calendar. Set status to previous status (%s)", user.LastStatus)
			}
			err := m.setStatusOrAskUser(user, status, nil, true, busyStatus)
			if err != nil {
				return "", isStatusChanged, errors.Wrapf(err, "error in setting user status for user %s", user.MattermostUserID)
			}
			isStatusChanged = true
			return message, isStatusChanged, nil
		}

		// The user changed the status during the busy period, so it is not restored: the busy period is over,
		// and neither the status the plugin set nor the status from before the period applies any more.
		if err := m.Store.ClearUserBusyPeriod(user.MattermostUserID); err != nil {
			return "", isStatusChanged, errors.Wrapf(err, "error in clearing the busy period for user %s", user.MattermostUserID)
		}
		return message, isStatusChanged, nil
	}

	remoteHashes := []string{}
	for _, e := range events {
		if e.IsCancelled {
			continue
		}
		remoteHashes = append(remoteHashes, eventHash(e))
	}
	// Events are fetched ahead of time, so the next event is already stored while the current one runs.
	// The marker of the current event lets us notice when it starts, so that the status of its rule
	// is applied (e.g. focus time followed by a meeting).
	currentMarker := currentEventMarker + eventHash(current)
	remoteHashes = append(remoteHashes, currentMarker)

	if len(user.ActiveEvents) == 0 {
		var err error
		if currentStatus == busyStatus {
			user.LastStatus = ""
			if status.Manual {
				user.LastStatus = currentStatus
			}
			user.BusyStatus = busyStatus
			err = m.Store.StoreUser(user)
			if err != nil {
				return "", isStatusChanged, errors.Wrapf(err, "error in storing user %s", user.MattermostUserID)
			}
			err = m.Store.StoreUserActiveEvents(user.MattermostUserID, remoteHashes)
			if err != nil {
				return "", isStatusChanged, errors.Wrapf(err, "error in storing active events for user %s", user.MattermostUserID)
			}
			return "User was already marked as busy. No status change.", isStatusChanged, nil
		}
		err = m.setStatusOrAskUser(user, status, current, false, busyStatus)
		if err != nil {
			return "", isStatusChanged, errors.Wrapf(err, "error in setting user status for user %s", user.MattermostUserID)
		}
		isStatusChanged = true
		err = m.Store.StoreUserActiveEvents(user.MattermostUserID, remoteHashes)
		if err != nil {
			return "", isStatusChanged, errors.Wrapf(err, "error in storing active events for user %s", user.MattermostUserID)
		}
		return fmt.Sprintf("User was free, but is now busy (%s). Set status to busy.", busyStatus), isStatusChanged, nil
	}

	newEventExists := false
	for _, r := range remoteHashes {
		if r == currentMarker {
			continue
		}
		found := false
		for _, loc := range user.ActiveEvents {
			if loc == r {
				found = true
				break
			}
		}
		if !found {
			newEventExists = true
			break
		}
	}

	currentEventChanged := !slices.Contains(user.ActiveEvents, currentMarker)
	// Only a status set by the plugin is switched to the status of the new current event:
	// a status the user set manually during the busy period is left alone.
	switchBusyStatus := currentEventChanged && user.IsPluginBusyStatus(currentStatus) && currentStatus != busyStatus

	if !newEventExists && !switchBusyStatus {
		if currentEventChanged {
			// Remember the new current event, so that a later manual status change is not mistaken for its start.
			if err := m.Store.StoreUserActiveEvents(user.MattermostUserID, remoteHashes); err != nil {
				return "", isStatusChanged, errors.Wrapf(err, "error in storing active events for user %s", user.MattermostUserID)
			}
		}
		return fmt.Sprintf("No change in active events. Total number of events: %d", len(events)), isStatusChanged, nil
	}

	message := "User is already busy. No status change."
	if currentStatus != busyStatus {
		err := m.setStatusOrAskUser(user, status, current, false, busyStatus)
		if err != nil {
			return "", isStatusChanged, errors.Wrapf(err, "error in setting user status for user %s", user.MattermostUserID)
		}
		isStatusChanged = true
		message = fmt.Sprintf("User was free, but is now busy. Set status to busy (%s).", busyStatus)
	}

	err := m.Store.StoreUserActiveEvents(user.MattermostUserID, remoteHashes)
	if err != nil {
		return "", isStatusChanged, errors.Wrapf(err, "error in storing active events for user %s", user.MattermostUserID)
	}

	return message, isStatusChanged, nil
}

// setStatusOrAskUser to which status change, and whether it should update the status automatically or ask the user.
// When the user is free, the busy period is ended in the store (active events included) once the status is changed
// or the confirmation is sent.
// - user: the user to change the status. We use user.LastStatus to determine the status the user had before the beginning of the meeting.
// - currentStatus: currentStatus, to decide whether to store this status when the user is free. This gets assigned to user.LastStatus at the beginning of the meeting.
// - current: the current event triggering this status change, shown in the confirmation; nil when the user is free
// - isFree: whether the user is free or busy, to decide to which status to change
// - busyStatus: the status to set when the user is busy
func (m *mscalendar) setStatusOrAskUser(user *store.User, currentStatus *model.Status, current *remote.Event, isFree bool, busyStatus string) error {
	toSet := model.StatusOnline
	lastStatus, newBusyStatus := user.LastStatus, user.BusyStatus
	if isFree {
		if user.LastStatus != "" {
			toSet = user.LastStatus
		}
		lastStatus = ""
		// The busy period is over whether or not the user confirms going back to the previous status.
		newBusyStatus = ""
	}

	// Switching between two busy events (e.g. focus time followed by a meeting with another status rule)
	// must keep the status the user had before the first one.
	busyTransition := !isFree && len(user.ActiveEvents) > 0 && user.IsPluginBusyStatus(currentStatus.Status)

	if !isFree {
		toSet = busyStatus
		if !user.Settings.GetConfirmation {
			if !busyTransition {
				lastStatus = ""
				if currentStatus.Manual {
					lastStatus = currentStatus.Status
				}
			}
			newBusyStatus = toSet
		}
	}

	// The user is stored only once the status is changed or the confirmation is sent: if that fails, the stored
	// statuses still match the real one, so the next sync retries instead of losing the status to restore.
	if !user.Settings.GetConfirmation {
		if _, err := m.PluginAPI.UpdateMattermostUserStatus(user.MattermostUserID, toSet); err != nil {
			return err
		}
	} else {
		url := fmt.Sprintf("%s%s%s", m.Config.PluginURLPath, config.PathPostAction, config.PathConfirmStatusChange)
		if _, err := m.Poster.DMWithAttachments(user.MattermostUserID, views.RenderStatusChangeNotificationView(current, toSet, url, !isFree, busyTransition)); err != nil {
			return err
		}
	}

	if isFree {
		// The confirmation already carries the status to go back to, so the last status can be cleared too.
		// The user is reloaded by the store, so that changes made during the sync are not overwritten.
		if err := m.Store.ClearUserBusyPeriod(user.MattermostUserID); err != nil {
			return err
		}
		user.ActiveEvents, user.LastStatus, user.BusyStatus = []string{}, lastStatus, newBusyStatus
		return nil
	}

	user.LastStatus, user.BusyStatus = lastStatus, newBusyStatus
	return m.Store.StoreUser(user)
}

func (m *mscalendar) GetCalendarEvents(user *User, start, end time.Time, excludeDeclined bool) (*remote.ViewCalendarResponse, error) {
	err := m.Filter(withClient)
	if err != nil {
		return nil, errors.Wrap(err, "error withClient in GetCalendarEvents")
	}

	events, err := m.client.GetEventsBetweenDates(user.Remote.ID, start, end)
	if err != nil {
		return nil, errors.Wrapf(err, "error getting events for user %s", user.MattermostUserID)
	}

	if excludeDeclined {
		events = m.excludeDeclinedEvents(events)
	}

	return &remote.ViewCalendarResponse{
		RemoteUserID: user.Remote.ID,
		Events:       events,
	}, nil
}

func (m *mscalendar) GetCalendarViews(users []*store.User) ([]*remote.ViewCalendarResponse, error) {
	err := m.Filter(withClient)
	if err != nil {
		return nil, fmt.Errorf("error withClient in GetCalendarViews: %w", err)
	}

	start := time.Now().UTC()
	end := time.Now().UTC().Add(calendarViewTimeWindowSize)

	params := []*remote.ViewCalendarParams{}
	for _, u := range users {
		params = append(params, &remote.ViewCalendarParams{
			RemoteUserID: u.Remote.ID,
			StartTime:    start,
			EndTime:      end,
		})
	}

	return m.client.DoBatchViewCalendarRequests(params)
}

func (m *mscalendar) notifyUpcomingEvents(mattermostUserID string, events []*remote.Event) {
	var timezone string
	for _, event := range events {
		if event.IsCancelled || !event.IsRegular() {
			continue
		}
		upcomingTime := time.Now().Add(upcomingEventNotificationTime)
		start := event.Start.Time()
		diff := start.Sub(upcomingTime)

		if (diff < upcomingEventNotificationWindow) && (diff > -upcomingEventNotificationWindow) {
			var err error
			if timezone == "" {
				timezone, err = m.GetTimezoneByID(mattermostUserID)
				if err != nil {
					m.Logger.Warnf("notifyUpcomingEvents error getting timezone. err=%v", err)
					return
				}
			}

			_, attachment, err := views.RenderUpcomingEventAsAttachment(event, timezone)
			if err != nil {
				m.Logger.Warnf("notifyUpcomingEvent error rendering schedule item. err=%v", err)
				continue
			}

			_, err = m.Poster.DMWithAttachments(mattermostUserID, attachment)
			if err != nil {
				m.Logger.Warnf("notifyUpcomingEvents error creating DM. err=%v", err)
				continue
			}

			// Process channel reminders
			eventMetadata, errMetadata := m.Store.LoadEventMetadata(event.ICalUID)
			if errMetadata != nil && !errors.Is(errMetadata, store.ErrNotFound) {
				m.Logger.With(bot.LogContext{
					"eventID": event.ID,
					"err":     errMetadata.Error(),
				}).Warnf("notifyUpcomingEvents error checking store for channel notifications")
				continue
			}

			if eventMetadata != nil {
				for channelID := range eventMetadata.LinkedChannelIDs {
					post := &model.Post{
						ChannelId: channelID,
						Message:   "Upcoming event",
					}
					attachment, errRender := views.RenderEventAsAttachment(event, timezone, views.ShowTimezoneOption(timezone))
					if errRender != nil {
						m.Logger.With(bot.LogContext{"err": errRender}).Errorf("notifyUpcomingEvents error rendering channel post")
						continue
					}
					model.ParseSlackAttachment(post, []*model.SlackAttachment{attachment})
					errPoster := m.Poster.CreatePost(post)
					if errPoster != nil {
						m.Logger.With(bot.LogContext{"err": errPoster}).Warnf("notifyUpcomingEvents error creating post in channel")
						continue
					}
				}
			}
		}
	}
}

const currentEventMarker = "current:"

func eventHash(e *remote.Event) string {
	return fmt.Sprintf("%s %s", e.ICalUID, e.Start.Time().UTC().Format(time.RFC3339))
}

// statusRuleOf returns the status rule of the event, or nil.
// Rules only apply to the user's own events (without guests or organized by the user),
// so that an invitation from someone else (e.g. "Отпуск Пети") does not change the status of every guest.
func statusRuleOf(rules []config.StatusRule, e *remote.Event) *config.StatusRule {
	if len(rules) == 0 || e == nil {
		return nil
	}
	if len(e.Attendees) > 0 && !e.IsOrganizer {
		return nil
	}
	return config.FindStatusRule(rules, e.NormalizedEventType(), e.Subject)
}

// filterBusyAndAttendeeEvents keeps the events that should affect the user's status:
//   - busy events with attendees (meetings);
//   - the user's own events matched by a status rule, even without attendees and even if shown as free,
//     since all-day events (e.g. out-of-office or vacation) are shown as free by default.
func filterBusyAndAttendeeEvents(events []*remote.Event, rules []config.StatusRule) []*remote.Event {
	result := []*remote.Event{}
	for _, e := range events {
		if e.IsCancelled {
			continue
		}

		// Not setting status for events without attendees since those are unlikely to be meetings.
		if statusRuleOf(rules, e) != nil || (e.ShowAs == "busy" && len(e.Attendees) >= 1) {
			result = append(result, e)
		}
	}
	return result
}

// filterStatusChangingEvents drops the events whose status rule says to leave the colored status unchanged
// (status "none"). Events matched by a rule without a status are kept and use the user's settings.
func filterStatusChangingEvents(events []*remote.Event, rules []config.StatusRule) []*remote.Event {
	result := []*remote.Event{}
	for _, e := range events {
		if rule := statusRuleOf(rules, e); rule != nil && !rule.ChangesStatus() {
			continue
		}
		result = append(result, e)
	}
	return result
}

// currentEvent returns the event that defines the status now, among the events that have already started:
// events matched by a status rule win over the others, and a rule higher in the list wins over a lower one,
// so that e.g. an out-of-office event is not hidden by a recurring meeting. Among events of the same priority,
// the latest started one wins. If no event has started yet, the first upcoming one is returned.
// The events must be sorted by start time.
func currentEvent(events []*remote.Event, rules []config.StatusRule) *remote.Event {
	now := time.Now()
	var current *remote.Event
	currentRank := 0
	for _, e := range events {
		if current != nil && e.Start.Time().After(now) {
			break
		}
		rank := statusRuleRank(rules, statusRuleOf(rules, e))
		if current == nil || rank <= currentRank {
			current, currentRank = e, rank
		}
	}
	return current
}

// statusRuleRank returns the position of the rule in the configured list, or the list length for no rule.
func statusRuleRank(rules []config.StatusRule, rule *config.StatusRule) int {
	for i := range rules {
		if &rules[i] == rule {
			return i
		}
	}
	return len(rules)
}

// updatesStatus reports whether the plugin changes the colored status of the user: for all busy events,
// or only for the events whose status rule sets a status (see IsConfiguredForRuleStatusUpdates).
// A busy period the plugin started is followed to its end even if the settings or the rules changed meanwhile,
// so that the previous status comes back. Otherwise a user who chose "Don't set status for me" is left alone.
func updatesStatus(user *store.User, rules []config.StatusRule) bool {
	if user.IsConfiguredForStatusUpdates() || user.BusyStatus != "" {
		return true
	}
	if !user.IsConfiguredForRuleStatusUpdates() {
		return false
	}
	// Active events without a busy status: a confirmation was sent, the period still has to be ended.
	return hasStatusChangingRule(rules) || len(user.ActiveEvents) > 0
}

// hasStatusChangingRule reports whether any rule sets its own colored status (dnd or away).
func hasStatusChangingRule(rules []config.StatusRule) bool {
	for i := range rules {
		if rules[i].StatusOverride() != "" {
			return true
		}
	}
	return false
}

// filterRuleStatusEvents keeps only the events whose status rule sets its own colored status (dnd or away):
// a rule without a status uses the one from the user's settings, which the user has not chosen.
func filterRuleStatusEvents(events []*remote.Event, rules []config.StatusRule) []*remote.Event {
	result := []*remote.Event{}
	for _, e := range events {
		if rule := statusRuleOf(rules, e); rule != nil && rule.StatusOverride() != "" {
			result = append(result, e)
		}
	}
	return result
}

func (m *mscalendar) statusRules() []config.StatusRule {
	if m.Config == nil {
		return nil
	}
	return m.Config.ParsedStatusRules
}

// busyStatusForEvent returns the colored status to set for an event with the given rule:
// the status of the rule, or the one chosen in the user's settings.
func busyStatusForEvent(user *store.User, rule *config.StatusRule) string {
	if rule != nil {
		if status := rule.StatusOverride(); status != "" {
			return status
		}
	}
	return user.DefaultBusyStatus()
}

// isCustomStatusActive reports whether the custom status is set and not expired.
func isCustomStatusActive(cs *model.CustomStatus) bool {
	if cs == nil {
		return false
	}
	return cs.ExpiresAt.IsZero() || cs.ExpiresAt.After(time.Now())
}

// customStatusForEvent returns the custom status emoji and text for the event,
// using its status rule if any, and the event title otherwise.
func customStatusForEvent(event *remote.Event, rule *config.StatusRule) (emoji, text string) {
	title := strings.TrimSpace(event.Subject)
	emoji, text = defaultCustomStatusEmoji, title

	if rule != nil {
		text = strings.TrimSpace(rule.CustomStatusText(title))
		if rule.Emoji != "" {
			emoji = rule.Emoji
		}
	}

	if text == "" {
		text = defaultCustomStatusText
	}
	return emoji, text
}

// getMergedEvents accepts a sorted array of events, and returns events after merging them, if overlapping or if the meeting duration is less than StatusSyncJobInterval.
// Only events with the same status rule are merged, so that each keeps its own status.
// The input events are not modified: the result holds copies.
func getMergedEvents(events []*remote.Event, rules []config.StatusRule) []*remote.Event {
	if len(events) == 0 {
		return events
	}

	merged := make([]*remote.Event, len(events))
	for i, e := range events {
		c := *e
		merged[i] = &c
	}
	events = merged

	idx := 0
	for i := 1; i < len(events); i++ {
		if areEventsMergeable(events[idx], events[i]) && statusRuleOf(rules, events[idx]) == statusRuleOf(rules, events[i]) {
			if events[i].End.Time().After(events[idx].End.Time()) {
				events[idx].End = events[i].End
			}
		} else {
			idx++
			events[idx] = events[i]
		}
	}

	return events[0 : idx+1]
}

/*
areEventsMergeable function checks if two events can be merged into a single event.
There are two conditions that are being checked in the function:
  - If two events overlap, the end time of event1 will be
    greater than or equal to event2 and we can merge those events into a single event.
    For e.g.- event1: 1:01–1:04, event2: 1:03–1:05. Final event: 1:01–1:05.
  - If the difference between event1 end time and event1 start time isor equal to StatusSyncJobInterval and the difference between event2 start time and event1 end time is less than or equal to StatusSyncJobInterval. This is done to merge those events that occur within the time span of StatusSyncJobInterval.
    For e.g.- event1: 1:01–1:02, event2: 1:03–1:05, StatusSyncJobInterval: 5 mins. Final event: 1:01–1:05.
    This is done to avoid skipping of event2 as both events are fetched together in a single API call when the job runs every 5 minutes.
*/
func areEventsMergeable(event1, event2 *remote.Event) bool {
	return (event1.End.Time().UnixMicro() >= event2.Start.Time().UnixMicro()) || (event1.End.Time().Sub(event1.Start.Time()) <= StatusSyncJobInterval && event2.Start.Time().Sub(event1.End.Time()) <= StatusSyncJobInterval)
}
