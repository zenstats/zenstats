package stats

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zenstats/zenstats/pkg/response"
)

// QueryV2Request is the POST /api/v2/query request body.
type QueryV2Request struct {
	// Time range: period shorthand or from/to custom
	Period    string `json:"period"`     // day | p7 | p14 | p30 | custom
	DateRange string `json:"date_range"` // period alias, period takes precedence
	From      string `json:"from"`
	To        string `json:"to"`
	Date      string `json:"date"`

	// Metrics and dimensions
	Metrics    []string `json:"metrics"`
	Dimensions []string `json:"dimensions"`

	// Filters: filter tuple array or JSON string
	Filters json.RawMessage `json:"filters"`

	// 排序：[["visitors","desc"]]
	OrderBy [][]string `json:"order_by"`

	// Pagination
	Limit  int `json:"limit"`
	Offset int `json:"offset"`

	// 采样
	SampleThreshold int64 `json:"sample_threshold"`

	// 对比（仅聚合查询）：previous_period | year_over_year | custom
	// custom 模式下用 compare_from/compare_to 指定对比区间
	Compare     string `json:"compare"`
	CompareFrom string `json:"compare_from"`
	CompareTo   string `json:"compare_to"`
}

// QueryV2 POST /api/v2/query 通用查询入口，支持多维度、排序、offset Pagination。
//
//	@Summary		通用查询（v2）
//	@Description	POST-based query with full parameter support. More suitable for complex queries and SDK integration.
//	@Tags			统计分析
//	@Security		BearerAuth
//	@Security		APIKeyAuth
//	@Accept			json
//	@Produce		json
//	@Param			domain	path		string			true	"站点域名"
//	@Param			body	body		QueryV2Request	true	"查询参数"
//	@Success		200		{object}	response.SuccessResponse{data=any}
//	@Failure		400		{object}	response.ErrorResponse
//	@Failure		401		{object}	response.ErrorResponse
//	@Failure		500		{object}	response.ErrorResponse
//	@Router			/api/v2/query/{domain} [post]
func (s *StatsHandle) QueryV2() gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID := c.GetInt64("site_id")

		var req QueryV2Request
		if err := c.ShouldBindJSON(&req); err != nil {
			response.Error(c, http.StatusBadRequest, err)
			return
		}

		// date_range is an alias for period
		period := req.Period
		if period == "" {
			period = req.DateRange
		}
		if period == "" {
			period = "p30"
		}

		req.Date = statsDate(period, req.Date, time.Now())

		filtersStr := ""
		if len(req.Filters) > 0 && string(req.Filters) != "null" {
			filtersStr = string(req.Filters)
			if req.Filters[0] == '"' {
				if err := json.Unmarshal(req.Filters, &filtersStr); err != nil {
					response.Error(c, http.StatusBadRequest, err)
					return
				}
			}
		}

		limit := req.Limit
		if limit <= 0 {
			limit = 100
		}

		metricsStr := strings.Join(req.Metrics, ",")
		result, err := s.statsService.QueryV2(c, siteID, period, req.From, req.To, req.Date,
			metricsStr, filtersStr, req.OrderBy, limit, req.Offset, req.Dimensions, req.SampleThreshold,
			req.Compare, req.CompareFrom, req.CompareTo)
		if err != nil {
			respondQueryError(c, err)
			return
		}

		response.Success(c, result)
	}
}
