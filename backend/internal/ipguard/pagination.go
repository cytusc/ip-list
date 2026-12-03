package ipguard

import (
	"net/http"
	"strconv"
)

// Interactive lists stay bounded, but the bound is a range rather than a fixed
// page size: callers pass a default and the client may ask for anything between
// minPageSize and maxPageSize.
const (
	minPageSize = 20
	maxPageSize = 200
)

type listPage struct{ Page, Size, Total int }

func clampPageSize(size int) int {
	if size < minPageSize {
		return minPageSize
	}
	if size > maxPageSize {
		return maxPageSize
	}
	return size
}

func (a *app) listPage(w http.ResponseWriter, r *http.Request, size int, countSQL string, args ...any) (listPage, bool) {
	p := listPage{Page: 1, Size: clampPageSize(size)}
	query := r.URL.Query()
	if raw := query.Get("size"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 {
			apiError(w, 422, "每页条数必须是正整数", nil)
			return p, false
		}
		p.Size = clampPageSize(value)
	}
	if raw := query.Get("page"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 {
			apiError(w, 422, "页码必须是正整数", nil)
			return p, false
		}
		p.Page = value
	}
	if err := a.db.QueryRow(r.Context(), countSQL, args...).Scan(&p.Total); err != nil {
		dbError(w, err)
		return p, false
	}
	p.Page = min(p.Page, max(1, (p.Total+p.Size-1)/p.Size))
	w.Header().Set("X-Total-Count", strconv.Itoa(p.Total))
	w.Header().Set("X-Page", strconv.Itoa(p.Page))
	w.Header().Set("X-Page-Size", strconv.Itoa(p.Size))
	return p, true
}

func (p listPage) Offset() int { return (p.Page - 1) * p.Size }
