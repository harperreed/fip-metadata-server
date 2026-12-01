// ABOUTME: Reads Radio France's schedule of songs (the "pull" answer) for a channel.
// ABOUTME: Uses it to add album details, name the song on air on time and fill in the next song.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	// streamDelay is how far the audio trails the schedule's clock. The
	// schedule times a song by the studio; a listener hears it after the
	// stream's own delay and the player's buffer. Eight seconds is the value
	// Music Assistant's FIP provider uses for these streams.
	streamDelay = 8 * time.Second

	// scheduleTTL is how long a channel's schedule is reused. It is longer
	// than the live answer's cache because the schedule changes once a song.
	scheduleTTL = 10 * time.Second

	// scheduleRetryAfter is how long a channel goes without a schedule after
	// a failed fetch. Four channels have none at all, and a broken schedule
	// service must not slow down every request for the live answer.
	scheduleRetryAfter = time.Minute

	// scheduleTimeout bounds a request for a schedule. It is short because
	// the schedule only adds to the live answer.
	scheduleTimeout = 3 * time.Second

	// schedules remembers each channel's schedule by station ID.
	schedules      = map[int]cachedSchedule{}
	schedulesMutex sync.Mutex
)

// cachedSchedule is a channel's songs and the time until which they are reused.
type cachedSchedule struct {
	songs      []scheduledSong
	validUntil time.Time
}

// forgetSchedules drops every remembered schedule.
func forgetSchedules() {
	schedulesMutex.Lock()
	defer schedulesMutex.Unlock()
	schedules = map[int]cachedSchedule{}
}

// schedule returns a channel's songs, ordered by start, from memory when they
// are fresh enough. A channel without a schedule has no songs.
//
// The lock guards the memory only, not the fetch. Requests for one channel
// already wait for each other in getCachedData.
func schedule(station stationConfig) []scheduledSong {
	at := clock()

	schedulesMutex.Lock()
	cached, found := schedules[station.ID]
	schedulesMutex.Unlock()
	if found && at.Before(cached.validUntil) {
		return cached.songs
	}

	songs, err := fetchSchedule(station)
	validFor := scheduleTTL
	if err != nil {
		log.Printf("No schedule for station %d: %v", station.ID, err)
		validFor = scheduleRetryAfter
	}

	schedulesMutex.Lock()
	schedules[station.ID] = cachedSchedule{songs: songs, validUntil: at.Add(validFor)}
	schedulesMutex.Unlock()
	return songs
}

// songDetailKeys are the fields the schedule adds to a track of the response.
// A detail the schedule does not have is left out.
var songDetailKeys = []string{"album", "year", "label", "link"}

// scheduledSong is one song of a channel's schedule.
type scheduledSong struct {
	EmbedType          string   `json:"embedType"`
	SongID             string   `json:"songId"`
	Title              string   `json:"title"`
	Start              int64    `json:"start"`
	End                int64    `json:"end"`
	HighlightedArtists []string `json:"highlightedArtists"`
	Authors            string   `json:"authors"`
	CoverUUID          string   `json:"coverUuid"`
	Album              string   `json:"titreAlbum"`
	Year               int      `json:"anneeEditionMusique"`
	Label              string   `json:"label"`
	Link               string   `json:"path"`
}

// artist names who plays the song: the highlighted artists, or else the
// schedule's longer credit line.
func (s scheduledSong) artist() string {
	if len(s.HighlightedArtists) > 0 {
		return strings.Join(s.HighlightedArtists, ", ")
	}
	return s.Authors
}

// liveTrack describes the song the way the live answer describes a track, so
// that a song taken from the schedule goes through the same transform.
func (s scheduledSong) liveTrack() map[string]interface{} {
	return map[string]interface{}{
		"firstLine":  s.Title,
		"secondLine": s.artist(),
		"cover":      s.CoverUUID,
		"startTime":  s.Start,
		"endTime":    s.End,
		"songUuid":   s.SongID,
	}
}

// details returns the song's details under songDetailKeys, without the empty ones.
func (s scheduledSong) details() map[string]interface{} {
	details := map[string]interface{}{}
	if s.Album != "" {
		details["album"] = s.Album
	}
	if s.Year != 0 {
		details["year"] = s.Year
	}
	if s.Label != "" {
		details["label"] = s.Label
	}
	if s.Link != "" {
		details["link"] = s.Link
	}
	return details
}

// scheduleURL is the address of a channel's schedule.
func scheduleURL(station stationConfig) string {
	return fmt.Sprintf("%s/pull/%d", baseURL, station.ID)
}

// fetchSchedule gets a channel's songs from Radio France, ordered by start.
// Radio France has no schedule for some channels and answers 404 for them.
func fetchSchedule(station stationConfig) ([]scheduledSong, error) {
	data, err := fetchBody(scheduleURL(station), scheduleTimeout)
	if err != nil {
		return nil, err
	}
	return parseSchedule(data)
}

// parseSchedule reads the songs out of a schedule answer, ordered by start.
// Steps that are not songs (programmes) and steps it cannot read are skipped.
func parseSchedule(data []byte) ([]scheduledSong, error) {
	var answer struct {
		Steps map[string]json.RawMessage `json:"steps"`
	}
	if err := json.Unmarshal(data, &answer); err != nil {
		return nil, fmt.Errorf("error unmarshalling schedule: %v", err)
	}

	songs := make([]scheduledSong, 0, len(answer.Steps))
	for _, step := range answer.Steps {
		var song scheduledSong
		if err := json.Unmarshal(step, &song); err != nil {
			continue
		}
		if song.EmbedType != "song" || song.SongID == "" || song.Start == 0 || song.End == 0 {
			continue
		}
		songs = append(songs, song)
	}
	sort.Slice(songs, func(i, j int) bool { return songs[i].Start < songs[j].Start })
	return songs, nil
}

// applySchedule improves a live answer in place with the channel's schedule:
//   - a "now" that is a placeholder, or a song that has already ended or
//     that the listener does not hear yet, gives way to the song the schedule
//     has on air (the live answer names a new
//     song up to a minute or more after it started);
//   - a "next" that is a placeholder, or that does not start after "now"
//     (the late live answer's "next" is the song that just became "now"),
//     gives way to the song the schedule announces after "now"; without
//     such a song a "next" that repeats "now" is dropped;
//   - every track the schedule knows gets its details (songDetailKeys).
//
// at is the time whose audio the listener hears now, in Unix seconds.
func applySchedule(raw map[string]interface{}, songs []scheduledSong, at int64) {
	if len(songs) == 0 {
		return
	}

	now, _ := raw["now"].(map[string]interface{})
	if !onAir(now, at) {
		if song := songAt(songs, at); song != nil {
			now = song.liveTrack()
			raw["now"] = now
		}
	}

	next := firstTrack(raw["next"])
	if nowStart, ok := unixField(now, "startTime"); ok {
		nextStart, timed := unixField(next, "startTime")
		announced := trackSongID(next) != ""
		overtaken := announced && timed && nextStart <= nowStart
		if !announced || overtaken {
			if song := songAfter(songs, nowStart, at); song != nil {
				next = song.liveTrack()
				raw["next"] = []interface{}{next}
			} else if overtaken {
				next = nil
				delete(raw, "next")
			}
		}
	}

	byID := make(map[string]scheduledSong, len(songs))
	for _, song := range songs {
		byID[song.SongID] = song
	}
	for _, track := range []map[string]interface{}{now, next, firstTrack(raw["prev"])} {
		if song, ok := byID[trackSongID(track)]; ok {
			for key, value := range song.details() {
				track[key] = value
			}
		}
	}
}

// onAir tells whether a live track is a song or programme that has started
// and has not ended. A placeholder ("Le direct") has no start time and is
// never on air.
func onAir(track map[string]interface{}, at int64) bool {
	start, ok := unixField(track, "startTime")
	if !ok || start > at {
		return false
	}
	end, ok := unixField(track, "endTime")
	return !ok || at < end
}

// songAt returns the song on air at the given time, or nil. Songs can overlap
// by a second or two; the later one wins.
func songAt(songs []scheduledSong, at int64) *scheduledSong {
	for i := len(songs) - 1; i >= 0; i-- {
		if songs[i].Start <= at && at < songs[i].End {
			return &songs[i]
		}
	}
	return nil
}

// songAfter returns the first song that starts after the given start and has
// not ended at the given time, or nil.
func songAfter(songs []scheduledSong, start, at int64) *scheduledSong {
	for i := range songs {
		if songs[i].Start > start && songs[i].End > at {
			return &songs[i]
		}
	}
	return nil
}

// firstTrack returns the first track of a live answer's "next" or "prev"
// list, or nil.
func firstTrack(list interface{}) map[string]interface{} {
	tracks, ok := list.([]interface{})
	if !ok || len(tracks) == 0 {
		return nil
	}
	track, _ := tracks[0].(map[string]interface{})
	return track
}

// trackSongID returns a live track's song id, or "" for a placeholder.
func trackSongID(track map[string]interface{}) string {
	id, _ := track["songUuid"].(string)
	return id
}

// unixField reads a Unix time from a live track. Decoded JSON holds numbers
// as float64; tracks built from the schedule hold int64.
func unixField(track map[string]interface{}, key string) (int64, bool) {
	switch v := track[key].(type) {
	case float64:
		return int64(v), true
	case int64:
		return v, true
	}
	return 0, false
}
