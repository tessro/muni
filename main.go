package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

type Config struct {
	APIKey string `toml:"api_key"`
	Stops  []Stop `toml:"stops"`
}

type Stop struct {
	Agency   string `toml:"agency"`
	StopCode string `toml:"stop_code"`
	Name     string `toml:"name"`
}

type StopMonitoringResponse struct {
	ServiceDelivery ServiceDelivery `json:"ServiceDelivery"`
}

type ServiceDelivery struct {
	StopMonitoringDelivery StopMonitoringDelivery `json:"StopMonitoringDelivery"`
}

type StopMonitoringDelivery struct {
	MonitoredStopVisit []MonitoredStopVisit `json:"MonitoredStopVisit"`
}

type MonitoredStopVisit struct {
	MonitoredVehicleJourney MonitoredVehicleJourney `json:"MonitoredVehicleJourney"`
}

type MonitoredVehicleJourney struct {
	LineRef           string        `json:"LineRef"`
	DirectionRef      string        `json:"DirectionRef"`
	PublishedLineName string        `json:"PublishedLineName"`
	DestinationName   string        `json:"DestinationName"`
	Monitored         bool          `json:"Monitored"`
	Occupancy         string        `json:"Occupancy"` // full, seatsAvailable, standingAvailable
	MonitoredCall     MonitoredCall `json:"MonitoredCall"`
}

type MonitoredCall struct {
	StopPointRef          string `json:"StopPointRef"`
	StopPointName         string `json:"StopPointName"`
	AimedArrivalTime      string `json:"AimedArrivalTime"`
	ExpectedArrivalTime   string `json:"ExpectedArrivalTime"`
	AimedDepartureTime    string `json:"AimedDepartureTime"`
	ExpectedDepartureTime string `json:"ExpectedDepartureTime"`
}

type CacheEntry struct {
	FetchedAt time.Time              `json:"fetched_at"`
	Response  StopMonitoringResponse `json:"response"`
}

type Cache struct {
	Stops map[string]CacheEntry `json:"stops"` // key: agency|stop_code
}

const cacheTTL = 1 * time.Minute

func getCachePath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cache", "muni", "cache.json")
}

func loadCache() *Cache {
	data, err := os.ReadFile(getCachePath())
	if err != nil {
		return &Cache{Stops: make(map[string]CacheEntry)}
	}
	var cache Cache
	if err := json.Unmarshal(data, &cache); err != nil {
		return &Cache{Stops: make(map[string]CacheEntry)}
	}
	if cache.Stops == nil {
		cache.Stops = make(map[string]CacheEntry)
	}
	return &cache
}

func (c *Cache) save() error {
	path := getCachePath()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

func (c *Cache) get(agency, stopCode string) (*StopMonitoringResponse, bool) {
	key := agency + "|" + stopCode
	entry, ok := c.Stops[key]
	if !ok {
		return nil, false
	}
	if time.Since(entry.FetchedAt) > cacheTTL {
		return nil, false
	}
	return &entry.Response, true
}

func (c *Cache) set(agency, stopCode string, resp *StopMonitoringResponse) {
	key := agency + "|" + stopCode
	c.Stops[key] = CacheEntry{
		FetchedAt: time.Now(),
		Response:  *resp,
	}
}

func loadConfig() (*Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("could not find home directory: %w", err)
	}

	configPath := filepath.Join(home, ".munirc")
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("could not read config file %s: %w", configPath, err)
	}

	var config Config
	if err := toml.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("could not parse config file: %w", err)
	}

	if config.APIKey == "" {
		return nil, fmt.Errorf("api_key is required in config file")
	}

	if len(config.Stops) == 0 {
		return nil, fmt.Errorf("at least one stop is required in config file")
	}

	return &config, nil
}

func fetchStopMonitoring(apiKey, agency, stopCode string) (*StopMonitoringResponse, error) {
	baseURL := "https://api.511.org/transit/StopMonitoring"
	params := url.Values{}
	params.Set("api_key", apiKey)
	params.Set("agency", agency)
	params.Set("stopCode", stopCode)
	params.Set("format", "json")

	reqURL := baseURL + "?" + params.Encode()

	resp, err := http.Get(reqURL)
	if err != nil {
		return nil, fmt.Errorf("API request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("API returned status %d: %s", resp.StatusCode, string(body))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	// 511 API sometimes returns a BOM, strip it
	body = []byte(strings.TrimPrefix(string(body), "\ufeff"))

	var result StopMonitoringResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}

	return &result, nil
}

type Departure struct {
	Line        string
	Destination string
	Minutes     int
	Scheduled   time.Time
	Expected    time.Time
	IsRealTime  bool
	Occupancy   string // full, seatsAvailable, standingAvailable, or empty
}

func parseDepartures(resp *StopMonitoringResponse) []Departure {
	var departures []Departure
	now := time.Now()

	for _, visit := range resp.ServiceDelivery.StopMonitoringDelivery.MonitoredStopVisit {
		journey := visit.MonitoredVehicleJourney
		call := journey.MonitoredCall

		var departureTime time.Time
		var isRealTime bool

		// Prefer expected (real-time) over aimed (scheduled)
		if call.ExpectedDepartureTime != "" {
			if t, err := time.Parse(time.RFC3339, call.ExpectedDepartureTime); err == nil {
				departureTime = t
				isRealTime = journey.Monitored
			}
		} else if call.AimedDepartureTime != "" {
			if t, err := time.Parse(time.RFC3339, call.AimedDepartureTime); err == nil {
				departureTime = t
				isRealTime = false
			}
		} else if call.ExpectedArrivalTime != "" {
			if t, err := time.Parse(time.RFC3339, call.ExpectedArrivalTime); err == nil {
				departureTime = t
				isRealTime = journey.Monitored
			}
		} else if call.AimedArrivalTime != "" {
			if t, err := time.Parse(time.RFC3339, call.AimedArrivalTime); err == nil {
				departureTime = t
				isRealTime = false
			}
		}

		if departureTime.IsZero() {
			continue
		}

		minutes := int(departureTime.Sub(now).Minutes())
		if minutes < 0 {
			continue
		}

		lineName := journey.PublishedLineName
		if lineName == "" {
			lineName = journey.LineRef
		}

		departures = append(departures, Departure{
			Line:        lineName,
			Destination: journey.DestinationName,
			Minutes:     minutes,
			Expected:    departureTime,
			IsRealTime:  isRealTime,
			Occupancy:   journey.Occupancy,
		})
	}

	sort.Slice(departures, func(i, j int) bool {
		return departures[i].Minutes < departures[j].Minutes
	})

	return departures
}

type groupedDeparture struct {
	Line        string
	Destination string
	Times       []int
	Occupancies []string
	IsRealTime  []bool
}

func printDepartures(stopName string, departures []Departure) {
	fmt.Printf("\n%s\n", stopName)
	fmt.Println(strings.Repeat("-", len(stopName)))

	if len(departures) == 0 {
		fmt.Println("  No upcoming departures")
		return
	}

	// Group by line + destination, keep first 3 times
	groups := make(map[string]*groupedDeparture)
	var order []string

	for _, d := range departures {
		key := d.Line + "|" + d.Destination
		if g, ok := groups[key]; ok {
			if len(g.Times) < 3 {
				g.Times = append(g.Times, d.Minutes)
				g.Occupancies = append(g.Occupancies, d.Occupancy)
				g.IsRealTime = append(g.IsRealTime, d.IsRealTime)
			}
		} else {
			groups[key] = &groupedDeparture{
				Line:        d.Line,
				Destination: d.Destination,
				Times:       []int{d.Minutes},
				Occupancies: []string{d.Occupancy},
				IsRealTime:  []bool{d.IsRealTime},
			}
			order = append(order, key)
		}
	}

	for _, key := range order {
		g := groups[key]

		var timeParts []string
		for i, mins := range g.Times {
			rt := ""
			if g.IsRealTime[i] {
				rt = "*"
			}
			occ := formatOccupancy(g.Occupancies[i])
			if occ != "" {
				occ = " " + occ
			}

			var t string
			if mins == 0 {
				t = "Now"
			} else {
				t = fmt.Sprintf("%d", mins)
			}
			timeParts = append(timeParts, t+rt+occ)
		}

		timeStr := strings.Join(timeParts, ", ")
		fmt.Printf("  %-10s %-20s  %s\n", truncate(g.Line, 10), truncate(g.Destination, 20), timeStr)
	}
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-1] + "~"
}

func formatOccupancy(occupancy string) string {
	switch strings.ToLower(occupancy) {
	case "seatsavailable":
		return "[   ]" // empty
	case "standingavailable":
		return "[== ]" // some crowding
	case "full":
		return "[===]" // full
	default:
		return ""
	}
}

func main() {
	config, err := loadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		fmt.Fprintln(os.Stderr, "\nCreate ~/.munirc with:")
		fmt.Fprintln(os.Stderr, `
api_key = "your-511-api-key"

[[stops]]
agency = "SF"
stop_code = "15731"
name = "Powell Station Outbound"
`)
		os.Exit(1)
	}

	cache := loadCache()
	cacheUsed := false

	for _, stop := range config.Stops {
		var resp *StopMonitoringResponse
		var err error

		if cached, ok := cache.get(stop.Agency, stop.StopCode); ok {
			resp = cached
			cacheUsed = true
		} else {
			resp, err = fetchStopMonitoring(config.APIKey, stop.Agency, stop.StopCode)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error fetching %s: %v\n", stop.Name, err)
				continue
			}
			cache.set(stop.Agency, stop.StopCode, resp)
		}

		departures := parseDepartures(resp)

		displayName := stop.Name
		if displayName == "" {
			displayName = fmt.Sprintf("%s Stop %s", stop.Agency, stop.StopCode)
		}

		printDepartures(displayName, departures)
	}

	if err := cache.save(); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not save cache: %v\n", err)
	}

	if cacheUsed {
		fmt.Println("\n* = real-time  (cached)")
	} else {
		fmt.Println("\n* = real-time")
	}
}
