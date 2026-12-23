package api

import (
	"encoding/json"
	"fmt"
	"log"
	"path/filepath"
	"strings"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/models"
)

// deriveSourceFormat projects one parsed source metadata snapshot onto the
// narrow read-only codec view surfaced by Import, Match, Books, and the
// existing-media review. It never reads the books table, never mutates the
// snapshot, and never reports raw tags. USAC is displayed for a probed
// xHE-AAC/AOT 42 stream; the container suffix is kept separately.
func deriveSourceFormat(snap *audio.SourceMetadata) *models.SourceFormat {
	if snap == nil {
		return nil
	}
	format := &models.SourceFormat{}
	codecs := distinctNonEmpty{}
	profiles := distinctNonEmpty{}
	containers := distinctNonEmpty{}

	var (
		weightedBitrate float64
		bitrateDuration float64
		bitrateSum      int64
		bitrateCount    int
	)
	for _, file := range snap.Files {
		if file.Error != "" {
			continue
		}
		if ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(file.File)), "."); ext != "" {
			containers.add(ext)
		}
		streams := file.AudioStreamRecords()
		if len(streams) > 0 {
			format.StreamCount += len(streams)
		}
		if codec := file.DisplayCodec(); codec != "" {
			codecs.add(codec)
		}
		profile := strings.TrimSpace(file.Profile)
		if profile == "" && len(streams) > 0 {
			profile = strings.TrimSpace(streams[0].Profile)
		}
		if profile != "" {
			profiles.add(profile)
		}
		if len(streams) > 0 && format.Channels == 0 && format.SampleRate == 0 && format.ChannelLayout == "" {
			first := streams[0]
			format.Channels = first.Channels
			format.ChannelLayout = strings.TrimSpace(first.ChannelLayout)
			format.SampleRate = first.SampleRate
			format.AudioConfiguration = strings.TrimSpace(first.AudioConfiguration)
		}
		bitrate := file.PrimaryAudioBitrateBPS()
		if bitrate > 0 {
			bitrateSum += bitrate
			bitrateCount++
			if file.DurationSeconds > 0 {
				weightedBitrate += float64(bitrate) * file.DurationSeconds
				bitrateDuration += file.DurationSeconds
			}
		}
	}
	format.Codec = codecs.join()
	format.Profile = profiles.join()
	format.Container = containers.join()
	if bitrateDuration > 0 {
		format.AudioBitrateBPS = int64(weightedBitrate / bitrateDuration)
	} else if bitrateCount > 0 {
		format.AudioBitrateBPS = bitrateSum / int64(bitrateCount)
	}
	if format.AudioConfiguration == "" {
		format.AudioConfiguration = format.Codec
	}
	if format.Codec == "" && format.Container == "" && format.AudioBitrateBPS == 0 &&
		format.Channels == 0 && format.SampleRate == 0 && format.StreamCount == 0 {
		return nil
	}
	return format
}

// attachSourceFormat batch-loads the stored source metadata for the given
// books and sets only the narrow SourceFormat projection. Best-effort: a
// missing or undecodable row leaves the projection nil; a query failure is
// logged and never fails the response.
func (h *Handler) attachSourceFormat(books []models.BookWithPeople) {
	if h == nil || h.svc == nil || h.svc.DB == nil || len(books) == 0 {
		return
	}
	placeholders := make([]string, len(books))
	args := make([]any, len(books))
	byID := make(map[int64][]*models.BookWithPeople, len(books))
	for i := range books {
		placeholders[i] = "?"
		args[i] = books[i].ID
		byID[books[i].ID] = append(byID[books[i].ID], &books[i])
	}
	rows, err := h.svc.DB.Query(
		fmt.Sprintf("SELECT book_id, payload FROM book_source_metadata WHERE book_id IN (%s)", strings.Join(placeholders, ",")),
		args...,
	)
	if err != nil {
		log.Printf("attach source format: query book_source_metadata: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var bookID int64
		var payload []byte
		if err := rows.Scan(&bookID, &payload); err != nil {
			log.Printf("attach source format: scan row: %v", err)
			continue
		}
		matches := byID[bookID]
		if len(matches) == 0 {
			continue
		}
		var snap audio.SourceMetadata
		if err := json.Unmarshal(payload, &snap); err != nil {
			continue
		}
		for _, book := range matches {
			book.SourceFormat = deriveSourceFormat(&snap)
		}
	}
	if err := rows.Err(); err != nil {
		log.Printf("attach source format: read rows: %v", err)
	}
}

// distinctNonEmpty preserves first-seen order, matching the other source
// projections' deterministic ordering.
type distinctNonEmpty struct {
	seen   map[string]bool
	values []string
}

func (d *distinctNonEmpty) add(value string) {
	if value == "" {
		return
	}
	if d.seen == nil {
		d.seen = make(map[string]bool)
	}
	if d.seen[value] {
		return
	}
	d.seen[value] = true
	d.values = append(d.values, value)
}

func (d *distinctNonEmpty) join() string { return strings.Join(d.values, ", ") }
