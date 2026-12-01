// ABOUTME: HTTP server that serves now-playing metadata for FIP and its webradios.
// ABOUTME: Reshapes Radio France's live answer, adds stream URLs and song details, and caches it.
package main

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
)

// CachedResponse stores the response data and the time it was cached
type CachedResponse struct {
	Data     []byte
	CachedAt time.Time
}

// stationConfig holds the numeric ID and API format for a FIP channel
type stationConfig struct {
	ID     int
	Format string
}

// streamVariant describes one Icecast quality variant of a channel's audio stream.
type streamVariant struct {
	Suffix  string
	Bitrate int
	Format  string
}

var (
	cache      = make(map[string]CachedResponse)
	cacheMutex sync.Mutex
	cacheTTL   = 1 * time.Second // Cache Time-To-Live
	baseURL    = "https://api.radiofrance.fr/livemeta"

	// liveTimeout bounds a request for a channel's now-playing answer. The
	// channel's other requests wait for it, so it must not hang.
	liveTimeout = 10 * time.Second

	// clock tells the current time; tests replace it.
	clock = time.Now

	// stationMap maps channel names to their Radio France station IDs and API formats.
	// The main FIP station uses "webrf_fip_player"; webradios use "webrf_webradio_player".
	stationMap = map[string]stationConfig{
		"fip":                {ID: 7, Format: "webrf_fip_player"},
		"fip_rock":           {ID: 64, Format: "webrf_webradio_player"},
		"fip_jazz":           {ID: 65, Format: "webrf_webradio_player"},
		"fip_groove":         {ID: 66, Format: "webrf_webradio_player"},
		"fip_world":          {ID: 69, Format: "webrf_webradio_player"},
		"fip_nouveautes":     {ID: 70, Format: "webrf_webradio_player"},
		"fip_reggae":         {ID: 71, Format: "webrf_webradio_player"},
		"fip_electro":        {ID: 74, Format: "webrf_webradio_player"},
		"fip_metal":          {ID: 77, Format: "webrf_webradio_player"},
		"fip_pop":            {ID: 78, Format: "webrf_webradio_player"},
		"fip_hiphop":         {ID: 95, Format: "webrf_webradio_player"},
		"fip_cultes":         {ID: 709, Format: "webrf_webradio_player"},
		"fip_sacre_francais": {ID: 96, Format: "webrf_webradio_player"},
	}

	// streamBaseURL is the Icecast host serving the live audio for every channel.
	streamBaseURL = "https://icecast.radiofrance.fr"

	// streamVariants lists the quality variants published for every channel,
	// highest bitrate first. Bitrates are the values Icecast reports in its
	// icy-br header. The main FIP channel additionally offers midfi.aac and
	// lofi variants, but those 404 on the webradios, so only the two variants
	// that exist for every channel are advertised.
	streamVariants = []streamVariant{
		{Suffix: "hifi.aac", Bitrate: 192, Format: "aac"},
		{Suffix: "midfi.mp3", Bitrate: 128, Format: "mp3"},
	}
)

// streamSlug converts a channel name into its Icecast mount name by dropping
// the underscores, e.g. "fip_sacre_francais" becomes "fipsacrefrancais".
func streamSlug(station string) string {
	return strings.ReplaceAll(station, "_", "")
}

// streamSources lists the playable audio streams for a channel, highest
// bitrate first.
//
// The livemeta API carries no stream URLs. The Radio France API this server
// previously proxied did, and clients read them from now.media.sources to
// start playback, so they are rebuilt here from the channel name.
func streamSources(station string) []interface{} {
	slug := streamSlug(station)
	sources := make([]interface{}, 0, len(streamVariants))
	for _, variant := range streamVariants {
		sources = append(sources, map[string]interface{}{
			"url":     fmt.Sprintf("%s/%s-%s", streamBaseURL, slug, variant.Suffix),
			"bitrate": variant.Bitrate,
			"format":  variant.Format,
		})
	}
	return sources
}

// liveURL is the address of a channel's now-playing answer.
func liveURL(station stationConfig) string {
	return fmt.Sprintf("%s/live/%d/%s", baseURL, station.ID, station.Format)
}

func main() {
	router := mux.NewRouter()

	// API route
	router.HandleFunc("/api/metadata/{param}", handler).Methods("GET")

	// Serve the index.html file for documentation
	router.PathPrefix("/").Handler(http.FileServer(http.Dir("./static/")))

	log.Println("Server starting on :8080")
	log.Fatal(http.ListenAndServe(":8080", router))
}

// setCORSHeaders lets browser clients read the response from any origin. It
// applies to error responses too: without it a browser reports a failed
// request as a CORS error and the message in the body is unreachable.
func setCORSHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Requested-With, Accept, Origin, User-Agent, Cache-Control, Pragma")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Max-Age", "86400")
	w.Header().Set("Access-Control-Allow-Origin", "*")
}

func handler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	fipParam, ok := vars["param"]
	if !ok {
		log.Println("Missing 'param' parameter in request")
		http.Error(w, "Missing 'param' parameter", http.StatusBadRequest)
		return
	}

	log.Printf("Fetching data for param: %s\n", fipParam)
	data, etag, err := getCachedData(fipParam)
	if err != nil {
		log.Printf("Error fetching data for param: %s, error: %v\n", fipParam, err)
		errorResponse := map[string]string{
			"error":   "API Error",
			"message": err.Error(),
		}
		jsonResp, _ := json.Marshal(errorResponse)
		w.Header().Set("Content-Type", "application/json")
		setCORSHeaders(w)
		w.WriteHeader(http.StatusInternalServerError)
		if _, err := w.Write(jsonResp); err != nil {
			log.Printf("Error writing error response: %v", err)
		}
		return
	}

	// Check if the client has a cached version
	clientETag := r.Header.Get("If-None-Match")
	if clientETag == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", etag)
	setCORSHeaders(w)
	if _, err := w.Write(data); err != nil {
		log.Printf("Error writing response: %v", err)
		http.Error(w, "Error writing response", http.StatusInternalServerError)
		return
	}

}

// stationLocks holds one lock per channel. A channel's lock makes its
// requests share one fetch, and a slow fetch holds up that channel only.
var stationLocks = func() map[string]*sync.Mutex {
	locks := make(map[string]*sync.Mutex, len(stationMap))
	for station := range stationMap {
		locks[station] = &sync.Mutex{}
	}
	return locks
}()

func getCachedData(param string) ([]byte, string, error) {
	// An unknown channel has no lock: its fetch fails without a request.
	if lock, ok := stationLocks[param]; ok {
		lock.Lock()
		defer lock.Unlock()
	}

	// cacheMutex guards the map only, never a fetch.
	cacheMutex.Lock()
	cachedResponse, found := cache[param]
	cacheMutex.Unlock()

	if found && time.Since(cachedResponse.CachedAt) < cacheTTL {
		log.Printf("Cache hit for param: %s\n", param)
		return cachedResponse.Data, generateETag(cachedResponse.Data), nil
	}
	log.Printf("Cache miss for param: %s, fetching new data\n", param)

	data, err := fetchMetadata(param)
	if err != nil {
		return nil, "", err
	}

	cacheMutex.Lock()
	cache[param] = CachedResponse{Data: data, CachedAt: time.Now()}
	cacheMutex.Unlock()

	return data, generateETag(data), nil
}

// Make fetchMetadata a variable so it can be replaced in tests
var fetchMetadata = func(param string) ([]byte, error) {
	station, ok := stationMap[param]
	if !ok {
		return nil, fmt.Errorf("unknown station: %s", param)
	}

	data, err := fetchBody(liveURL(station), liveTimeout)
	if err != nil {
		return nil, fmt.Errorf("error fetching data for %s: %v", param, err)
	}

	var rawResponse map[string]interface{}
	if err := json.Unmarshal(data, &rawResponse); err != nil {
		return nil, fmt.Errorf("error unmarshalling JSON response for %s: %v", param, err)
	}

	if rawResponse == nil {
		return nil, fmt.Errorf("received null response from FIP API for %s", param)
	}

	// Read the clock after the schedule: fetching it can take seconds.
	songs := schedule(station)
	heardAt := clock().Add(-streamDelay).Unix()
	applySchedule(rawResponse, songs, heardAt)

	transformed := transformResponse(rawResponse, param)

	result, err := json.Marshal(transformed)
	if err != nil {
		return nil, fmt.Errorf("error marshalling transformed response for %s: %v", param, err)
	}

	return result, nil
}

// fetchBody gets a Radio France answer within the given time and returns its
// body, unpacked.
func fetchBody(url string, timeout time.Duration) ([]byte, error) {
	log.Printf("Fetching data from: %s\n", url)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("error creating request: %v", err)
	}
	req.Header.Set("Accept-Encoding", "gzip, deflate")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("received non-200 response code: %d", resp.StatusCode)
	}

	// Handle gzip-compressed responses
	var reader io.Reader = resp.Body
	if resp.Header.Get("Content-Encoding") == "gzip" {
		gzReader, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("error creating gzip reader: %v", err)
		}
		defer gzReader.Close()
		reader = gzReader
	}

	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("error reading response body: %v", err)
	}
	return data, nil
}

const visualBaseURL = "https://www.radiofrance.fr/pikapi/images"

// transformTrack converts a track from the new livemeta format to the old format
// that the frontend expects: firstLine/secondLine as objects with title, visuals with card src.
func transformTrack(track map[string]interface{}) map[string]interface{} {
	result := map[string]interface{}{}

	// firstLine: string → {title: string}
	if fl, ok := track["firstLine"].(string); ok {
		result["firstLine"] = map[string]interface{}{"title": fl}
	}
	// secondLine: string → {title: string}
	if sl, ok := track["secondLine"].(string); ok {
		result["secondLine"] = map[string]interface{}{"title": sl}
	}

	// cover UUID → visuals.card.src
	if cover, ok := track["cover"].(string); ok && cover != "" {
		result["visuals"] = map[string]interface{}{
			"card": map[string]interface{}{
				"src": fmt.Sprintf("%s/%s", visualBaseURL, cover),
			},
		}
	}

	// Preserve timing fields
	if v, ok := track["startTime"]; ok {
		result["startTime"] = v
	}
	if v, ok := track["endTime"]; ok {
		result["endTime"] = v
	}
	if v, ok := track["songUuid"]; ok {
		result["songUuid"] = v
	}

	// Preserve the song details the schedule added
	for _, key := range songDetailKeys {
		if v, ok := track[key]; ok {
			result[key] = v
		}
	}

	return result
}

// transformResponse converts the livemeta API response to the format the frontend expects.
func transformResponse(raw map[string]interface{}, stationName string) map[string]interface{} {
	result := map[string]interface{}{
		"stationName":    stationName,
		"delayToRefresh": raw["delayToRefresh"],
	}

	// Transform "now" (single object) and attach the channel's audio streams.
	// They belong to the channel rather than the track, but clients expect them
	// under "now", which is where the previous API exposed them.
	if now, ok := raw["now"].(map[string]interface{}); ok {
		track := transformTrack(now)
		track["media"] = map[string]interface{}{"sources": streamSources(stationName)}
		result["now"] = track
	}

	// Transform "next" (array → first element as single object for backward compat)
	if nextArr, ok := raw["next"].([]interface{}); ok && len(nextArr) > 0 {
		if nextTrack, ok := nextArr[0].(map[string]interface{}); ok {
			result["next"] = transformTrack(nextTrack)
		}
	}

	// Transform "prev" (array → first element as single object)
	if prevArr, ok := raw["prev"].([]interface{}); ok && len(prevArr) > 0 {
		if prevTrack, ok := prevArr[0].(map[string]interface{}); ok {
			result["prev"] = transformTrack(prevTrack)
		}
	}

	return result
}

func generateETag(data []byte) string {
	// Generate a SHA-256 hash of the JSON data
	hash := sha256.Sum256(data)
	etag := hex.EncodeToString(hash[:])
	return "\"" + etag + "\""
}
