package admin

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/zenstats/zenstats/config"
	"github.com/zenstats/zenstats/internal/ingestion"
	"github.com/zenstats/zenstats/internal/store/clickhouse/models"
	"github.com/zenstats/zenstats/internal/store/clickhouse/repository"
)

func TestRecoveryAdminContract(t *testing.T) {
	oldPath, oldMonitor := config.Conf.DataPath, ingestion.Default
	defer func() { config.Conf.DataPath, ingestion.Default = oldPath, oldMonitor }()
	root := t.TempDir()
	fixture, err := os.ReadFile("../../../data/GeoLite2-City.mmdb.test")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "GeoLite2-City.mmdb"), fixture, 0600); err != nil {
		t.Fatal(err)
	}
	config.Conf.DataPath = root
	ingestion.Default = ingestion.NewMonitor()
	s, err := repository.OpenSpool[models.Events](root, "events", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRejected("private-token", []*models.Events{{Name: "private-name", CountryCode: "bad"}}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	ingestion.Default.CapacityRejected("events")
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/api/admin/ingestion-quality", nil)
	new(AdminHandler).GetIngestionQuality()(c)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(w.Code)
	}
	for _, secret := range []string{root, "private-token", "private-name", ".json.blocked", "failed-batches"} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatal("private spool content returned")
		}
	}
	var body struct {
		Code int `json:"code"`
		Data struct {
			Health map[string]struct {
				Limit  int64             `json:"limit_bytes"`
				Used   int64             `json:"used_bytes"`
				Age    *float64          `json:"oldest_pending_seconds"`
				Alerts map[string]string `json:"alerts"`
			} `json:"spool_health"`
			Recovery map[string]struct {
				Status string         `json:"status"`
				Stock  map[string]int `json:"stock"`
				Totals map[string]int `json:"since_start"`
			} `json:"recovery"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	r := body.Data.Recovery["events"]
	h := body.Data.Health["events"]
	if h.Used <= 0 || h.Limit != 1<<20 || h.Age == nil || *h.Age != 0 || h.Alerts["capacity"] != "critical" || body.Data.Health["sessions"].Alerts == nil {
		t.Fatal(h)
	}
	if body.Code != 200 || r.Status != "enabled" || body.Data.Recovery["sessions"].Status != "disabled" || r.Stock["isolated_batches"] != 1 || r.Totals["isolated_rows"] != 1 {
		t.Fatal(r)
	}
	for _, key := range []string{"recovered_rows", "recovered_batches", "unknown_unretained_rows", "confirmed_dropped_rows", "isolated_batches", "unreadable_isolated_batches"} {
		if _, ok := r.Totals[key]; !ok {
			t.Fatal(key)
		}
	}
	for _, key := range []string{"pending_batches", "pending_rows", "isolated_rows", "unreadable_isolated_batches"} {
		if _, ok := r.Stock[key]; !ok {
			t.Fatal(key)
		}
	}
}
