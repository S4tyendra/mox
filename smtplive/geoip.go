package smtplive

import (
	"bufio"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mjl-/mox/mlog"
	"github.com/mjl-/mox/mox-"
)

// Country lookups use the free "IP to Country Lite" database by DB-IP
// (https://db-ip.com, CC BY 4.0). It is downloaded to the data directory on first
// use and refreshed monthly.

type range4 struct {
	start, end uint32
	cc         [2]byte
}

type range6 struct {
	start, end uint64 // First 64 bits of address.
	cc         [2]byte
}

var geo struct {
	sync.Mutex
	v4      []range4
	v6      []range6
	loaded  time.Time
	loading bool
}

// Enable starts loading the geoip database (in the background). Before this is
// called, lookups return an empty country. Called when the live map is used.
func Enable() {
	geo.Lock()
	defer geo.Unlock()
	if geo.loading || (!geo.loaded.IsZero() && time.Since(geo.loaded) < 32*24*time.Hour) {
		return
	}
	geo.loading = true
	go func() {
		log := mlog.New("smtplive", nil)
		defer func() {
			if x := recover(); x != nil {
				log.Error("geoip load panic", slog.Any("err", x))
			}
			geo.Lock()
			geo.loading = false
			geo.Unlock()
		}()
		if err := loadGeo(log); err != nil {
			log.Errorx("loading geoip database", err)
			geo.Lock()
			geo.loaded = time.Now().Add(-31 * 24 * time.Hour) // Retry in a day.
			geo.Unlock()
		}
	}()
}

var startOnce sync.Once

// enableIfPresent loads the database if it was downloaded before, so countries
// are known for connections before the live map is first opened.
func enableIfPresent() {
	startOnce.Do(func() {
		if _, err := os.Stat(geoPath()); err == nil {
			Enable()
		}
	})
}

// GeoStatus returns whether the database is loaded and how many ranges it has.
func GeoStatus() (loaded bool, ranges int) {
	geo.Lock()
	defer geo.Unlock()
	return len(geo.v4) > 0, len(geo.v4) + len(geo.v6)
}

func geoPath() string {
	return mox.DataDirPath("geoip-country-lite.csv.gz")
}

func loadGeo(log mlog.Log) error {
	p := geoPath()
	fi, err := os.Stat(p)
	if err != nil || time.Since(fi.ModTime()) > 32*24*time.Hour {
		if err := downloadGeo(log, p); err != nil {
			if fi == nil {
				return err
			}
			log.Errorx("refreshing geoip database, using old copy", err)
		}
	}
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	var v4 []range4
	var v6 []range6
	br := bufio.NewReaderSize(gz, 64*1024)
	for {
		line, err := br.ReadString('\n')
		if line != "" {
			t := strings.Split(strings.TrimSpace(line), ",")
			if len(t) == 3 && len(t[2]) == 2 && t[2] != "ZZ" {
				a, b := net.ParseIP(t[0]), net.ParseIP(t[1])
				cc := [2]byte{t[2][0], t[2][1]}
				if a4, b4 := a.To4(), b.To4(); a4 != nil && b4 != nil {
					v4 = append(v4, range4{binary.BigEndian.Uint32(a4), binary.BigEndian.Uint32(b4), cc})
				} else if a != nil && b != nil {
					v6 = append(v6, range6{binary.BigEndian.Uint64(a.To16()[:8]), binary.BigEndian.Uint64(b.To16()[:8]), cc})
				}
			}
		}
		if err == io.EOF {
			break
		} else if err != nil {
			return err
		}
	}
	slices.SortFunc(v4, func(a, b range4) int { return cmp64(uint64(a.start), uint64(b.start)) })
	slices.SortFunc(v6, func(a, b range6) int { return cmp64(a.start, b.start) })
	geo.Lock()
	geo.v4, geo.v6, geo.loaded = v4, v6, time.Now()
	geo.Unlock()
	log.Info("geoip database loaded", slog.Int("v4", len(v4)), slog.Int("v6", len(v6)))
	return nil
}

func cmp64(a, b uint64) int {
	if a < b {
		return -1
	} else if a > b {
		return 1
	}
	return 0
}

func downloadGeo(log mlog.Log, p string) error {
	var lastErr error
	now := time.Now().UTC()
	// The file for the current month may not be published yet early in the month.
	for _, t := range []time.Time{now, now.AddDate(0, -1, 0)} {
		url := fmt.Sprintf("https://download.db-ip.com/free/dbip-country-lite-%s.csv.gz", t.Format("2006-01"))
		log.Info("downloading geoip database", slog.String("url", url))
		client := http.Client{Timeout: 2 * time.Minute}
		resp, err := client.Get(url)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			lastErr = fmt.Errorf("%s: %s", url, resp.Status)
			continue
		}
		tmp := p + ".tmp"
		f, err := os.Create(tmp)
		if err == nil {
			_, err = io.Copy(f, io.LimitReader(resp.Body, 100<<20))
			if xerr := f.Close(); err == nil {
				err = xerr
			}
		}
		resp.Body.Close()
		if err == nil {
			err = os.Rename(tmp, p)
		}
		if err != nil {
			os.Remove(tmp)
			return err
		}
		return nil
	}
	return lastErr
}

// Country returns the ISO 3166 alpha-2 code for ip, or empty.
func Country(ip net.IP) string {
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
		return ""
	}
	geo.Lock()
	defer geo.Unlock()
	if ip4 := ip.To4(); ip4 != nil {
		v := binary.BigEndian.Uint32(ip4)
		i, _ := slices.BinarySearchFunc(geo.v4, v, func(r range4, v uint32) int { return cmp64(uint64(r.start), uint64(v)) })
		// i is first range with start >= v.
		if i < len(geo.v4) && geo.v4[i].start == v {
			return string(geo.v4[i].cc[:])
		}
		if i > 0 && geo.v4[i-1].end >= v {
			return string(geo.v4[i-1].cc[:])
		}
		return ""
	}
	if len(ip) != net.IPv6len {
		return ""
	}
	v := binary.BigEndian.Uint64(ip[:8])
	i, _ := slices.BinarySearchFunc(geo.v6, v, func(r range6, v uint64) int { return cmp64(r.start, v) })
	if i < len(geo.v6) && geo.v6[i].start == v {
		return string(geo.v6[i].cc[:])
	}
	if i > 0 && geo.v6[i-1].end >= v {
		return string(geo.v6[i-1].cc[:])
	}
	return ""
}
