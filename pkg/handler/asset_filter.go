package handler

import (
	"errors"
	"maps"
	"sort"
	"strconv"
	"strings"

	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/sdk-go/model"
)

const assetFilterBatchSize = 100

// The set of supported protocols is fixed for this KoKo build.
var supportedAssetProtocols = func() string {
	protocols := srvconn.SupportedProtocols()
	sort.Strings(protocols)
	return strings.Join(protocols, ",")
}()

// Apply the terminal's sort setting in Core before pagination. Preserve the
// returned order for both display and selection by index.
func assetListParams(sortBy string) map[string]string {
	params := map[string]string{
		"fields": "id,name,address,comment,platform,org_id,org_name,is_active,type,category",
	}
	switch sortBy {
	case "name":
		params["order"] = "name"
	case "ip":
		params["order"] = "address"
	}
	return params
}

// Core computes both totals in the same search, node, type or favorite scope.
func (u *UserSelectHandler) retrieveRemoteAssetPage(req model.PaginationParam, path string, filters map[string]string) []model.PermAsset {
	pageSize := req.PageSize
	if pageSize <= 0 {
		pageSize = assetFilterBatchSize
	}
	params := assetListParams(u.h.terminalConf.AssetListSortBy)
	params["limit"] = strconv.Itoa(pageSize)
	params["offset"] = strconv.Itoa(max(0, req.Offset))
	params["connectable_protocols"] = supportedAssetProtocols
	if req.Category != "" {
		params["category"] = req.Category
	}
	if req.Type != "" {
		params["type"] = req.Type
	}
	if len(req.Searches) > 0 {
		searches := make([]string, len(req.Searches))
		for i, search := range req.Searches {
			searches[i] = strings.TrimSpace(search)
		}
		params["search"] = strings.Join(searches, ",")
	}
	var page struct {
		model.PaginationResponse
		UnfilteredCount *int `json:"unfiltered_count"`
	}
	_, err := u.h.jmsService.Call("GET", path, nil, &page, params, filters)
	if err == nil && page.UnfilteredCount == nil {
		err = errors.New("missing unfiltered_count in connectable asset response")
	}
	if err != nil {
		logger.Errorf("Get filtered user assets and counts failed: %s", err)
		u.loadErr = err
		return nil
	}
	response := page.PaginationResponse
	if req.PageSize <= 0 {
		all := response.Data
		for response.NextURL != "" {
			response, err = u.h.jmsService.GetNextURLPermAssets(response.NextURL)
			if err != nil {
				logger.Errorf("Get next filtered user assets failed: %s", err)
				u.loadErr = err
				return nil
			}
			all = append(all, response.Data...)
		}
		response.Data, response.Total = all, len(all)
		response.NextURL, response.PreviousURL = "", ""
	}
	u.allAssetCount = page.UnfilteredCount
	assets := u.updateRemotePageData(req, response)
	u.markConnectableAssets(assets)
	return assets
}

// The optional all-assets cache has no protocol fields. Resolve eligibility in
// bounded batches once per cache load, retaining local search/hidden-field rules.
func (u *UserSelectHandler) filterLocalAssets(assets []model.PermAsset) []model.PermAsset {
	shared := u.localConnectable != nil
	if !shared {
		u.localConnectable = make(map[string]bool)
	}
	if u.h != nil && u.h.jmsService != nil {
		ids := make([]string, 0, assetFilterBatchSize)
		lookup := func() error {
			var response model.PaginationResponse
			_, err := u.h.jmsService.Call("GET", u.assetListPath(), nil, &response, map[string]string{
				"limit": strconv.Itoa(len(ids)), "offset": "0",
				"id__in": strings.Join(ids, ","), "is_active": "true",
				"protocols": supportedAssetProtocols, "fields": "id,is_active",
			})
			if err != nil {
				return err
			}
			// A TUI command may still be reading the previously published map.
			if shared {
				u.localConnectable = maps.Clone(u.localConnectable)
				shared = false
			}
			for _, id := range ids {
				u.localConnectable[id] = false
			}
			for _, asset := range response.Data {
				u.localConnectable[asset.ID] = asset.IsActive
			}
			ids = ids[:0]
			return nil
		}
		for i, asset := range assets {
			if _, known := u.localConnectable[asset.ID]; asset.IsActive && !known {
				ids = append(ids, asset.ID)
			}
			if len(ids) == assetFilterBatchSize || i == len(assets)-1 && len(ids) > 0 {
				if err := lookup(); err != nil {
					logger.Errorf("Get local asset protocol support failed: %s", err)
					u.loadErr = err
					return nil
				}
			}
		}
	}
	filtered := make([]model.PermAsset, 0, len(assets))
	for _, asset := range assets {
		if asset.IsActive && (u.h == nil || u.h.jmsService == nil || u.localConnectable[asset.ID]) {
			filtered = append(filtered, asset)
		}
	}
	return filtered
}

func (u *UserSelectHandler) markConnectableAssets(assets []model.PermAsset) {
	u.connectable = make([]bool, len(assets))
	for i := range assets {
		u.connectable[i] = true
	}
}
