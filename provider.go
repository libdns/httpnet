// Package httpnet implements a libdns provider for the http.net DNS API.
//
// Authentication uses an API token from the http.net partner portal.
// Write operations may return a "pending" status; the package handles this by
// falling back to a follow-up read to retrieve assigned record IDs.
package httpnet

import (
	"context"
	"fmt"
	"net/http"
	"sync"

	"github.com/libdns/libdns"
)

// Provider implements the libdns DNS provider interfaces for http.net.
type Provider struct {
	// AuthToken is the http.net API authentication token.
	AuthToken string `json:"auth_token,omitempty"`

	// BaseURL optionally overrides the default API base URL. Useful for tests.
	BaseURL string `json:"base_url,omitempty"`

	// HTTPClient optionally overrides the default HTTP client.
	HTTPClient *http.Client `json:"-"`

	mu         sync.Mutex
	zoneCache  map[string]string // FQDN zone -> zoneConfigId
	clientOnce sync.Once
	client     *http.Client
}

// GetRecords lists all the records in the zone.
func (p *Provider) GetRecords(ctx context.Context, zone string) ([]libdns.Record, error) {
	zoneID, err := p.getZoneID(ctx, zone)
	if err != nil {
		return nil, fmt.Errorf("httpnet: GetRecords %s: %w", zone, err)
	}

	apiRecs, err := p.listRecords(ctx, zoneID)
	if err != nil {
		return nil, fmt.Errorf("httpnet: GetRecords %s: %w", zone, err)
	}

	records := make([]libdns.Record, 0, len(apiRecs))
	for _, r := range apiRecs {
		records = append(records, toLibdnsRecord(r, zone))
	}
	return records, nil
}

// AppendRecords adds records to the zone. It returns the records that were added.
func (p *Provider) AppendRecords(ctx context.Context, zone string, records []libdns.Record) ([]libdns.Record, error) {
	toAdd := make([]apiRecord, len(records))
	for i, r := range records {
		toAdd[i] = fromLibdnsRecord(r, zone)
	}

	allRecords, err := p.updateZoneRecords(ctx, zone, toAdd, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("httpnet: AppendRecords %s: %w", zone, err)
	}

	// When the API responds "pending" the body is null; re-fetch to get assigned IDs.
	if len(allRecords) == 0 {
		zoneID, err := p.getZoneID(ctx, zone)
		if err != nil {
			return nil, fmt.Errorf("httpnet: AppendRecords %s: %w", zone, err)
		}
		allRecords, err = p.listRecords(ctx, zoneID)
		if err != nil {
			return nil, fmt.Errorf("httpnet: AppendRecords %s: %w", zone, err)
		}
	}

	// Match created records back by name+type+content to return their assigned IDs.
	type key struct{ name, typ, content string }
	byKey := make(map[key]apiRecord, len(allRecords))
	for _, r := range allRecords {
		byKey[key{r.Name, r.Type, r.Content}] = r
	}

	result := make([]libdns.Record, len(records))
	for i, r := range toAdd {
		if found, ok := byKey[key{r.Name, r.Type, r.Content}]; ok {
			result[i] = toLibdnsRecord(found, zone)
		} else {
			result[i] = records[i]
		}
	}
	return result, nil
}

// SetRecords replaces the RRset (all records sharing the same name and type)
// for each (name, type) present in records. Existing records at those RRsets
// that are not in the input are deleted. Other RRsets in the zone are untouched.
func (p *Provider) SetRecords(ctx context.Context, zone string, records []libdns.Record) ([]libdns.Record, error) {
	zoneID, err := p.getZoneID(ctx, zone)
	if err != nil {
		return nil, fmt.Errorf("httpnet: SetRecords %s: %w", zone, err)
	}

	existing, err := p.listRecords(ctx, zoneID)
	if err != nil {
		return nil, fmt.Errorf("httpnet: SetRecords %s: %w", zone, err)
	}

	// Group the input by (name, type) — each such group is a full RRset replacement.
	type rrsetKey struct{ name, typ string }
	desired := make(map[rrsetKey][]apiRecord)
	order := make([]rrsetKey, 0)
	for _, rec := range records {
		apiRec := fromLibdnsRecord(rec, zone)
		k := rrsetKey{apiRec.Name, apiRec.Type}
		if _, seen := desired[k]; !seen {
			order = append(order, k)
		}
		desired[k] = append(desired[k], apiRec)
	}

	// Index existing records by RRset so we can compute diff per RRset.
	existingByRRset := make(map[rrsetKey][]apiRecord)
	for _, r := range existing {
		k := rrsetKey{r.Name, r.Type}
		existingByRRset[k] = append(existingByRRset[k], r)
	}

	var toAdd, toModify, toDelete []apiRecord

	for _, k := range order {
		want := desired[k]
		have := existingByRRset[k]

		// Greedy content match to reuse existing IDs where possible; saves
		// churn and keeps IDs stable when only TTL or priority changes.
		usedHave := make([]bool, len(have))
		leftover := make([]apiRecord, 0, len(want))

		for _, w := range want {
			matched := false
			for i := range have {
				if usedHave[i] {
					continue
				}
				if have[i].Content == w.Content {
					w.ID = have[i].ID
					if have[i].TTL != w.TTL || have[i].Priority != w.Priority {
						toModify = append(toModify, w)
					}
					usedHave[i] = true
					matched = true
					break
				}
			}
			if !matched {
				leftover = append(leftover, w)
			}
		}

		// Remaining desired records without a content-match: reuse any still-unused
		// existing ID (as a modify) before creating new records.
		for _, w := range leftover {
			reused := false
			for i := range have {
				if usedHave[i] {
					continue
				}
				w.ID = have[i].ID
				toModify = append(toModify, w)
				usedHave[i] = true
				reused = true
				break
			}
			if !reused {
				toAdd = append(toAdd, w)
			}
		}

		// Any existing records in this RRset not reused must be deleted.
		for i := range have {
			if !usedHave[i] {
				toDelete = append(toDelete, have[i])
			}
		}
	}

	if len(toAdd) == 0 && len(toModify) == 0 && len(toDelete) == 0 {
		return records, nil
	}

	if _, err := p.updateZoneRecords(ctx, zone, toAdd, toModify, toDelete); err != nil {
		return nil, fmt.Errorf("httpnet: SetRecords %s: %w", zone, err)
	}
	return records, nil
}

// DeleteRecords deletes records from the zone. Matching rules (per libdns v1):
//
//   - If a record's RR has both Name and non-empty Data, delete the record whose
//     (name, type, content) matches exactly.
//   - If a record's RR has Name and Type but empty Data, delete the entire
//     RRset at that name and type.
//
// Returns the records that were deleted.
func (p *Provider) DeleteRecords(ctx context.Context, zone string, records []libdns.Record) ([]libdns.Record, error) {
	zoneID, err := p.getZoneID(ctx, zone)
	if err != nil {
		return nil, fmt.Errorf("httpnet: DeleteRecords %s: %w", zone, err)
	}

	existing, err := p.listRecords(ctx, zoneID)
	if err != nil {
		return nil, fmt.Errorf("httpnet: DeleteRecords %s: %w", zone, err)
	}

	var toDelete []apiRecord
	var deleted []libdns.Record
	seen := make(map[string]bool) // existing record IDs already marked for deletion

	for _, rec := range records {
		target := fromLibdnsRecord(rec, zone)
		wholeRRset := target.Content == ""

		for i, e := range existing {
			if seen[e.ID] {
				continue
			}
			if e.Name != target.Name || e.Type != target.Type {
				continue
			}
			if !wholeRRset && e.Content != target.Content {
				continue
			}
			toDelete = append(toDelete, existing[i])
			deleted = append(deleted, toLibdnsRecord(existing[i], zone))
			seen[e.ID] = true
			if !wholeRRset {
				break
			}
		}
	}

	if len(toDelete) == 0 {
		return deleted, nil
	}

	if _, err := p.updateZoneRecords(ctx, zone, nil, nil, toDelete); err != nil {
		return nil, fmt.Errorf("httpnet: DeleteRecords %s: %w", zone, err)
	}
	return deleted, nil
}

// ListZones returns the zones available in the http.net account.
func (p *Provider) ListZones(ctx context.Context) ([]libdns.Zone, error) {
	zones, err := p.listAllZoneConfigs(ctx)
	if err != nil {
		return nil, fmt.Errorf("httpnet: ListZones: %w", err)
	}
	result := make([]libdns.Zone, 0, len(zones))
	for _, z := range zones {
		name := z.Name
		if name != "" && name[len(name)-1] != '.' {
			name += "."
		}
		result = append(result, libdns.Zone{Name: name})
	}
	return result, nil
}

// Interface guards — compile-time checks that Provider implements the libdns interfaces.
var (
	_ libdns.RecordGetter   = (*Provider)(nil)
	_ libdns.RecordAppender = (*Provider)(nil)
	_ libdns.RecordSetter   = (*Provider)(nil)
	_ libdns.RecordDeleter  = (*Provider)(nil)
	_ libdns.ZoneLister     = (*Provider)(nil)
)
