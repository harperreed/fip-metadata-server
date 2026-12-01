// ABOUTME: Tests for the song details taken from Radio France's schedule (the "pull" answer).
// ABOUTME: Covers parsing, the album details, the on-time current song and the announced next song.
package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// scheduleJSON is a cut-down schedule answer: three songs in a row, out of
// order, plus a programme step that is not a song.
const scheduleJSON = `{
  "stationId": 64,
  "steps": {
    "c_64": {"embedType": "song", "title": "Third Song", "songId": "song-3",
             "start": 1700000600, "end": 1700000900, "highlightedArtists": ["Third Artist"],
             "authors": "Third Artist & Someone", "coverUuid": "cover-3",
             "titreAlbum": "Third Album", "anneeEditionMusique": 2023, "label": "THIRD LABEL",
             "path": "https://music.example/third"},
    "a_64": {"embedType": "song", "title": "First Song", "songId": "song-1",
             "start": 1700000000, "end": 1700000300, "highlightedArtists": ["First Artist"],
             "coverUuid": "cover-1", "titreAlbum": "First Album",
             "anneeEditionMusique": 1971, "label": "FIRST LABEL",
             "path": "https://music.example/first"},
    "b_64": {"embedType": "song", "title": "Second Song", "songId": "song-2",
             "start": 1700000300, "end": 1700000600, "highlightedArtists": [],
             "authors": "Second Author", "coverUuid": "cover-2", "titreAlbum": "Second Album",
             "anneeEditionMusique": null, "label": null, "path": null},
    "p_64": {"embedType": "expression", "title": "A programme",
             "start": 1700000000, "end": 1700003600}
  }
}`

// apiStub is a stand-in for Radio France's API.
type apiStub struct {
	// scheduleRequests counts the requests for the schedule.
	scheduleRequests atomic.Int64
	// scheduleDelay makes the schedule answer late.
	scheduleDelay time.Duration
}

// fakeAPI serves a live answer and a schedule answer the way Radio France
// does, on /livemeta/live/... and /livemeta/pull/... . An empty schedule
// answers 404, as Radio France does for the stations it has no schedule for.
// The schedules remembered from earlier tests are forgotten.
func fakeAPI(t *testing.T, live, schedule string) *apiStub {
	t.Helper()
	stub := &apiStub{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/livemeta/live/"):
			_, _ = w.Write([]byte(live))
		case strings.HasPrefix(r.URL.Path, "/livemeta/pull/"):
			stub.scheduleRequests.Add(1)
			time.Sleep(stub.scheduleDelay)
			if schedule == "" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(schedule))
		default:
			http.NotFound(w, r)
		}
	}))
	originalBaseURL := baseURL
	baseURL = server.URL + "/livemeta"
	forgetSchedules()
	t.Cleanup(func() {
		baseURL = originalBaseURL
		forgetSchedules()
		server.Close()
	})
	return stub
}

// setClock fixes the server's idea of the current time for one test.
func setClock(t *testing.T, unix int64) {
	t.Helper()
	originalClock := clock
	clock = func() time.Time { return time.Unix(unix, 0) }
	t.Cleanup(func() { clock = originalClock })
}

// fetchTracks runs the real fetch against the fake API and returns the
// response as a generic map.
func fetchTracks(t *testing.T, station string) map[string]interface{} {
	t.Helper()
	data, err := fetchMetadata(station)
	if err != nil {
		t.Fatalf("fetchMetadata returned an error: %v", err)
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(data, &resp); err != nil {
		t.Fatalf("response is not valid JSON: %v", err)
	}
	return resp
}

func track(t *testing.T, resp map[string]interface{}, key string) map[string]interface{} {
	t.Helper()
	tr, ok := resp[key].(map[string]interface{})
	if !ok {
		t.Fatalf("expected %q to be an object, got %v", key, resp[key])
	}
	return tr
}

func title(t *testing.T, tr map[string]interface{}, line string) string {
	t.Helper()
	obj, ok := tr[line].(map[string]interface{})
	if !ok {
		t.Fatalf("expected %s to be an object, got %v", line, tr[line])
	}
	s, _ := obj["title"].(string)
	return s
}

func TestParseSchedule(t *testing.T) {
	songs, err := parseSchedule([]byte(scheduleJSON))
	if err != nil {
		t.Fatalf("parseSchedule returned an error: %v", err)
	}
	if len(songs) != 3 {
		t.Fatalf("expected the 3 songs without the programme, got %d: %+v", len(songs), songs)
	}
	for i, want := range []string{"song-1", "song-2", "song-3"} {
		if songs[i].SongID != want {
			t.Errorf("songs must be ordered by start: position %d is %q, want %q", i, songs[i].SongID, want)
		}
	}
	first := songs[0]
	if first.Album != "First Album" || first.Year != 1971 || first.Label != "FIRST LABEL" ||
		first.Link != "https://music.example/first" {
		t.Errorf("song details not read: %+v", first)
	}
}

func TestParseScheduleRejectsNonJSON(t *testing.T) {
	if _, err := parseSchedule([]byte("<!DOCTYPE html><pre>Cannot GET /pull/78</pre>")); err == nil {
		t.Error("expected an error for an answer that is not JSON")
	}
}

func TestSongDetailsAddedToCurrentSong(t *testing.T) {
	fakeAPI(t, `{
	  "now": {"firstLine": "First Song", "secondLine": "First Artist", "songUuid": "song-1",
	          "cover": "cover-1", "startTime": 1700000000, "endTime": 1700000300},
	  "next": [{"firstLine": "Second Song", "secondLine": "Second Author", "songUuid": "song-2",
	            "startTime": 1700000300, "endTime": 1700000600}],
	  "prev": []
	}`, scheduleJSON)
	setClock(t, 1700000100)

	resp := fetchTracks(t, "fip_rock")

	now := track(t, resp, "now")
	if now["album"] != "First Album" {
		t.Errorf("now.album = %v, want First Album", now["album"])
	}
	if now["year"] != float64(1971) {
		t.Errorf("now.year = %v, want 1971", now["year"])
	}
	if now["label"] != "FIRST LABEL" {
		t.Errorf("now.label = %v, want FIRST LABEL", now["label"])
	}
	if now["link"] != "https://music.example/first" {
		t.Errorf("now.link = %v, want the schedule's link", now["link"])
	}

	// A detail the schedule leaves empty is left out rather than sent as "" or 0.
	next := track(t, resp, "next")
	if next["album"] != "Second Album" {
		t.Errorf("next.album = %v, want Second Album", next["album"])
	}
	for _, key := range []string{"year", "label", "link"} {
		if v, ok := next[key]; ok {
			t.Errorf("next.%s should be absent when the schedule has none, got %v", key, v)
		}
	}
}

func TestEndedSongReplacedByTheOneOnAir(t *testing.T) {
	// The live answer still names the first song 60 seconds after it ended.
	fakeAPI(t, `{
	  "now": {"firstLine": "First Song", "secondLine": "First Artist", "songUuid": "song-1",
	          "cover": "cover-1", "startTime": 1700000000, "endTime": 1700000300},
	  "next": [{"firstLine": "Le direct", "secondLine": "La radio", "songUuid": null,
	            "startTime": null, "endTime": null}],
	  "prev": []
	}`, scheduleJSON)
	setClock(t, 1700000360)

	resp := fetchTracks(t, "fip_rock")

	now := track(t, resp, "now")
	if got := title(t, now, "firstLine"); got != "Second Song" {
		t.Errorf("now.firstLine.title = %q, want the song on air, Second Song", got)
	}
	// Without highlighted artists the schedule's authors name the artist.
	if got := title(t, now, "secondLine"); got != "Second Author" {
		t.Errorf("now.secondLine.title = %q, want Second Author", got)
	}
	if now["startTime"] != float64(1700000300) || now["endTime"] != float64(1700000600) {
		t.Errorf("now should carry the schedule's times, got %v to %v", now["startTime"], now["endTime"])
	}
	if now["songUuid"] != "song-2" {
		t.Errorf("now.songUuid = %v, want song-2", now["songUuid"])
	}
	card := now["visuals"].(map[string]interface{})["card"].(map[string]interface{})
	if card["src"] != visualBaseURL+"/cover-2" {
		t.Errorf("now.visuals.card.src = %v, want the schedule's cover", card["src"])
	}
	if now["album"] != "Second Album" {
		t.Errorf("now.album = %v, want Second Album", now["album"])
	}
	// The streams belong to the station, so a replaced song keeps them.
	if _, ok := now["media"].(map[string]interface{}); !ok {
		t.Errorf("now.media missing after the song was replaced: %v", now["media"])
	}

	// The placeholder under next gives way to the song the schedule announces.
	next := track(t, resp, "next")
	if got := title(t, next, "firstLine"); got != "Third Song" {
		t.Errorf("next.firstLine.title = %q, want Third Song", got)
	}
	if got := title(t, next, "secondLine"); got != "Third Artist" {
		t.Errorf("next.secondLine.title = %q, want the highlighted artist", got)
	}
}

func TestPlaceholderReplacedByTheSongOnAir(t *testing.T) {
	fakeAPI(t, `{
	  "now": {"firstLine": "Le direct", "secondLine": "La radio", "songUuid": null,
	          "cover": "station-cover", "startTime": null, "endTime": null},
	  "next": [], "prev": []
	}`, scheduleJSON)
	setClock(t, 1700000700)

	now := track(t, fetchTracks(t, "fip_rock"), "now")
	if got := title(t, now, "firstLine"); got != "Third Song" {
		t.Errorf("now.firstLine.title = %q, want Third Song", got)
	}
}

func TestCurrentSongKeptWhenStillOnAir(t *testing.T) {
	// The live answer is trusted while its song has not ended, even when the
	// schedule knows the song under another id.
	fakeAPI(t, `{
	  "now": {"firstLine": "A Live Song", "secondLine": "A Live Artist", "songUuid": "unknown",
	          "startTime": 1700000300, "endTime": 1700000600},
	  "next": [{"firstLine": "Announced", "secondLine": "By Live", "songUuid": "live-next",
	            "startTime": 1700000600, "endTime": 1700000700}],
	  "prev": []
	}`, scheduleJSON)
	setClock(t, 1700000400)

	resp := fetchTracks(t, "fip_rock")
	now := track(t, resp, "now")
	if got := title(t, now, "firstLine"); got != "A Live Song" {
		t.Errorf("now.firstLine.title = %q, want the live answer's song", got)
	}
	if _, ok := now["album"]; ok {
		t.Errorf("a song the schedule does not know gets no album, got %v", now["album"])
	}
	if got := title(t, track(t, resp, "next"), "firstLine"); got != "Announced" {
		t.Errorf("next.firstLine.title = %q, want the live answer's next song", got)
	}
}

func TestEndedSongKeptBetweenScheduledSongs(t *testing.T) {
	// After the last scheduled song no song is on air, so the live answer stands.
	fakeAPI(t, `{
	  "now": {"firstLine": "Third Song", "secondLine": "Third Artist", "songUuid": "song-3",
	          "startTime": 1700000600, "endTime": 1700000900},
	  "next": [], "prev": []
	}`, scheduleJSON)
	setClock(t, 1700000950)

	resp := fetchTracks(t, "fip_rock")
	if got := title(t, track(t, resp, "now"), "firstLine"); got != "Third Song" {
		t.Errorf("now.firstLine.title = %q, want Third Song", got)
	}
	if _, ok := resp["next"]; ok {
		t.Errorf("no song follows the last scheduled one, got next = %v", resp["next"])
	}
}

func TestLiveAnswerServedWithoutSchedule(t *testing.T) {
	live := `{
	  "now": {"firstLine": "First Song", "secondLine": "First Artist", "songUuid": "song-1",
	          "cover": "cover-1", "startTime": 1700000000, "endTime": 1700000300},
	  "next": [{"firstLine": "Le direct", "secondLine": "La radio", "songUuid": null,
	            "startTime": null, "endTime": null}],
	  "prev": []
	}`
	for name, schedule := range map[string]string{
		"station without a schedule": "",
		"schedule that is not JSON":  "<!DOCTYPE html>",
		"schedule without songs":     `{"steps": {}}`,
	} {
		t.Run(name, func(t *testing.T) {
			fakeAPI(t, live, schedule)
			setClock(t, 1700000360)

			resp := fetchTracks(t, "fip_pop")
			now := track(t, resp, "now")
			if got := title(t, now, "firstLine"); got != "First Song" {
				t.Errorf("now.firstLine.title = %q, want First Song", got)
			}
			if _, ok := now["album"]; ok {
				t.Errorf("no schedule, so no album expected, got %v", now["album"])
			}
			if got := title(t, track(t, resp, "next"), "firstLine"); got != "Le direct" {
				t.Errorf("next.firstLine.title = %q, want the live answer's Le direct", got)
			}
		})
	}
}

func TestNextMovesOnWhenItsSongBecomesNow(t *testing.T) {
	// The live answer is late: its "now" has ended and its "next" is on air.
	live := `{
	  "now": {"firstLine": "First Song", "secondLine": "First Artist", "songUuid": "song-1",
	          "startTime": 1700000000, "endTime": 1700000300},
	  "next": [{"firstLine": "Second Song", "secondLine": "Second Author", "songUuid": "song-2",
	            "startTime": 1700000300, "endTime": 1700000600}],
	  "prev": []
	}`

	t.Run("the schedule announces what follows", func(t *testing.T) {
		fakeAPI(t, live, scheduleJSON)
		setClock(t, 1700000360)

		resp := fetchTracks(t, "fip_rock")
		if got := title(t, track(t, resp, "now"), "firstLine"); got != "Second Song" {
			t.Fatalf("now.firstLine.title = %q, want Second Song", got)
		}
		if got := title(t, track(t, resp, "next"), "firstLine"); got != "Third Song" {
			t.Errorf("next.firstLine.title = %q, want Third Song, not the song now on air", got)
		}
	})

	t.Run("the schedule ends with the song on air", func(t *testing.T) {
		twoSongs := `{"steps": {
		  "a": {"embedType": "song", "title": "First Song", "songId": "song-1",
		        "start": 1700000000, "end": 1700000300},
		  "b": {"embedType": "song", "title": "Second Song", "songId": "song-2",
		        "start": 1700000300, "end": 1700000600}
		}}`
		fakeAPI(t, live, twoSongs)
		setClock(t, 1700000360)

		resp := fetchTracks(t, "fip_rock")
		if got := title(t, track(t, resp, "now"), "firstLine"); got != "Second Song" {
			t.Fatalf("now.firstLine.title = %q, want Second Song", got)
		}
		if next, ok := resp["next"]; ok {
			t.Errorf("next must not repeat the song on air, got %v", next)
		}
	})
}

func TestNextSkipsSongsThatHaveEnded(t *testing.T) {
	// Between two scheduled songs nothing is on air, so the ended live "now"
	// stays. The song after it has ended too and must not be announced.
	gapped := `{"steps": {
	  "a": {"embedType": "song", "title": "First Song", "songId": "song-1",
	        "start": 1700000000, "end": 1700000300},
	  "b": {"embedType": "song", "title": "Second Song", "songId": "song-2",
	        "start": 1700000300, "end": 1700000600},
	  "c": {"embedType": "song", "title": "Third Song", "songId": "song-3",
	        "start": 1700000700, "end": 1700000900}
	}}`
	fakeAPI(t, `{
	  "now": {"firstLine": "First Song", "secondLine": "First Artist", "songUuid": "song-1",
	          "startTime": 1700000000, "endTime": 1700000300},
	  "next": [], "prev": []
	}`, gapped)
	setClock(t, 1700000650)

	resp := fetchTracks(t, "fip_rock")
	if got := title(t, track(t, resp, "next"), "firstLine"); got != "Third Song" {
		t.Errorf("next.firstLine.title = %q, want Third Song", got)
	}
}

// liveFirstSong is a live answer that names the first scheduled song.
const liveFirstSong = `{
  "now": {"firstLine": "First Song", "secondLine": "First Artist", "songUuid": "song-1",
          "startTime": 1700000000, "endTime": 1700000300},
  "next": [], "prev": []
}`

func TestSongChangeWaitsForTheStreamDelay(t *testing.T) {
	// The schedule times songs by the studio. Listeners hear the stream
	// streamDelay later, so the first song is still in their ears just after
	// its scheduled end.
	fakeAPI(t, liveFirstSong, scheduleJSON)

	setClock(t, 1700000300+int64(streamDelay.Seconds())-1)
	if got := title(t, track(t, fetchTracks(t, "fip_rock"), "now"), "firstLine"); got != "First Song" {
		t.Errorf("before the delay has passed, now = %q, want First Song", got)
	}

	setClock(t, 1700000300+int64(streamDelay.Seconds()))
	if got := title(t, track(t, fetchTracks(t, "fip_rock"), "now"), "firstLine"); got != "Second Song" {
		t.Errorf("once the delay has passed, now = %q, want Second Song", got)
	}
}

func TestScheduleFetchedOncePerInterval(t *testing.T) {
	stub := fakeAPI(t, liveFirstSong, scheduleJSON)
	start := int64(1700000100)

	setClock(t, start)
	fetchTracks(t, "fip_rock")
	fetchTracks(t, "fip_rock")
	if got := stub.scheduleRequests.Load(); got != 1 {
		t.Errorf("two fetches in a row asked for the schedule %d times, want 1", got)
	}

	// Another station has its own schedule.
	fetchTracks(t, "fip_jazz")
	if got := stub.scheduleRequests.Load(); got != 2 {
		t.Errorf("a second station should fetch its own schedule, got %d requests", got)
	}

	setClock(t, start+int64(scheduleTTL.Seconds()))
	now := track(t, fetchTracks(t, "fip_rock"), "now")
	if got := stub.scheduleRequests.Load(); got != 3 {
		t.Errorf("after the interval the schedule should be fetched again, got %d requests", got)
	}
	if now["album"] != "First Album" {
		t.Errorf("now.album = %v, want First Album", now["album"])
	}
}

func TestMissingScheduleNotAskedForOnEveryRequest(t *testing.T) {
	stub := fakeAPI(t, liveFirstSong, "")
	start := int64(1700000100)

	setClock(t, start)
	fetchTracks(t, "fip_pop")
	setClock(t, start+int64(scheduleTTL.Seconds()))
	fetchTracks(t, "fip_pop")
	if got := stub.scheduleRequests.Load(); got != 1 {
		t.Errorf("a station without a schedule was asked %d times, want 1", got)
	}

	setClock(t, start+int64(scheduleRetryAfter.Seconds()))
	fetchTracks(t, "fip_pop")
	if got := stub.scheduleRequests.Load(); got != 2 {
		t.Errorf("after the retry interval the schedule should be asked for again, got %d requests", got)
	}
}

func TestSlowScheduleDoesNotHoldUpTheLiveAnswer(t *testing.T) {
	stub := fakeAPI(t, liveFirstSong, scheduleJSON)
	stub.scheduleDelay = 500 * time.Millisecond
	originalTimeout := scheduleTimeout
	scheduleTimeout = 50 * time.Millisecond
	t.Cleanup(func() { scheduleTimeout = originalTimeout })
	setClock(t, 1700000100)

	started := time.Now()
	now := track(t, fetchTracks(t, "fip_rock"), "now")
	if elapsed := time.Since(started); elapsed > 400*time.Millisecond {
		t.Errorf("the fetch waited %v for a slow schedule", elapsed)
	}
	if got := title(t, now, "firstLine"); got != "First Song" {
		t.Errorf("now.firstLine.title = %q, want the live answer's First Song", got)
	}
	if _, ok := now["album"]; ok {
		t.Errorf("no schedule arrived, so no album expected, got %v", now["album"])
	}
}

func TestLiveSongNotShownBeforeTheListenerHearsIt(t *testing.T) {
	// The live answer can name a song within seconds of its start in the
	// studio, while listeners still hear the song before it.
	fakeAPI(t, `{
	  "now": {"firstLine": "Second Song", "secondLine": "Second Author", "songUuid": "song-2",
	          "startTime": 1700000300, "endTime": 1700000600},
	  "next": [], "prev": []
	}`, scheduleJSON)
	setClock(t, 1700000303)

	resp := fetchTracks(t, "fip_rock")
	if got := title(t, track(t, resp, "now"), "firstLine"); got != "First Song" {
		t.Errorf("now.firstLine.title = %q, want First Song, which is still heard", got)
	}
	if got := title(t, track(t, resp, "next"), "firstLine"); got != "Second Song" {
		t.Errorf("next.firstLine.title = %q, want Second Song", got)
	}
}
