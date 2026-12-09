package admin

import (
	"context"
	"net/http"
	"time"
)

// usageTargetStat 是「路由目标最近活动」的一行：一条 (公开模型, 上游, 实际模型)
// 三元组在窗口内的调用次数、成功次数与最近时间。
//
// 为什么不复用 /usage/history：路由页只需要这 8 个标量，而 history 每条记录
// 还带 route_trace / error_detail 等大字段。1000 条完整记录在繁忙实例上可达
// MB 级，且超过 1000 条/窗口后「最近命中」本身就不准了。这里直接在 SQL 里
// GROUP BY，响应与内存都只和**目标数**成正比，而不是请求数。
//
// @ts-type UsageTargetStat
type usageTargetStat struct {
	PublicModel   string `json:"public_model"`
	ProviderID    string `json:"provider_id"`
	ProviderName  string `json:"provider_name"`
	UpstreamModel string `json:"upstream_model"`
	Calls         int64  `json:"calls"`
	Ok            int64  `json:"ok"`
	LastTs        int64  `json:"last_ts"`
	LastOkTs      int64  `json:"last_ok_ts"`
}

// @ts-type UsageTargetsPage
type usageTargetsResponse struct {
	Records []usageTargetStat `json:"records"`
	Total   int64             `json:"total"`
}

// Targets 返回路由目标在窗口内的活动聚合。
//
// 只打明细表，不 UNION 日归档：归档的粒度是「天」，没有逐次请求的 ts，
// 无法还原 last_ts / last_ok_ts。本端点服务的是「最近 24h 哪个目标在命中」，
// 窗口远小于明细保留期；传更早的窗口时，已归档的天不会出现 —— 这是显式取舍，
// 不静默用日初时间冒充请求时间。
//
// admin-only：路由页本身是管理员页面，且这是全站上游维度的聚合。
func (h *UsageHandler) Targets(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	from, to, _, err := queryRangeExplicit(r.URL.Query(), 24*time.Hour)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	rows, err := h.store.Reader().QueryContext(ctx, `
		SELECT public_model,
		       provider_id,
		       COALESCE(MAX(provider_name), '') AS provider_name,
		       upstream_model,
		       COUNT(*) AS calls,
		       COALESCE(SUM(CASE WHEN status = ? THEN 1 ELSE 0 END), 0) AS ok,
		       COALESCE(MAX(ts), 0) AS last_ts,
		       COALESCE(MAX(CASE WHEN status = ? THEN ts ELSE 0 END), 0) AS last_ok_ts
		FROM usage_records
		WHERE ts >= ? AND ts <= ?
		GROUP BY public_model, provider_id, upstream_model
		ORDER BY calls DESC`, "ok", "ok", from, to)
	if err != nil {
		writeServerError(w, "aggregate usage targets", err)
		return
	}
	defer rows.Close()

	records := make([]usageTargetStat, 0)
	for rows.Next() {
		var rec usageTargetStat
		if err := rows.Scan(&rec.PublicModel, &rec.ProviderID, &rec.ProviderName,
			&rec.UpstreamModel, &rec.Calls, &rec.Ok, &rec.LastTs, &rec.LastOkTs); err != nil {
			writeServerError(w, "scan usage targets", err)
			return
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		writeServerError(w, "iterate usage targets", err)
		return
	}
	writeJSON(w, http.StatusOK, usageTargetsResponse{Records: records, Total: int64(len(records))})
}
