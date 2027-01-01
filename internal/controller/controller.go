// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

// Package controller lists what a UniFi controller holds for one site.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"oddparts.dev/ubitofu/internal/policy"
)

const (
	settingsEndpoint     = "get/setting"
	globalConfigEndpoint = "v2/api/site/{site}/global/config/network" // one object, not a list
	networksEndpoint     = "rest/networkconf"
	peersType            = "unifi_wireguard_peer"
)

// Doer sends one request to the controller, as go-unifi's ApiClient.Do does.
type Doer interface {
	Do(ctx context.Context, method, path string, body, out any) error
}

// ServerError is a 5xx answer. A Doer returns it so that one collection the
// controller cannot list does not stop the read of the others.
type ServerError struct{ Status string }

func (e *ServerError) Error() string { return "the controller answered " + e.Status }

// Client reads one site.
type Client struct {
	API  Doer
	Site string
	// NotFound reports whether an error from API.Do is a 404. Nil treats none as one.
	NotFound func(error) bool
	// Extra is endpoints no resource type has. Failing to list one fails nothing.
	Extra []string
}

// Collection is what one Extra endpoint answered.
type Collection struct {
	Records   []json.RawMessage
	NotServed bool
	Err       error // why it was not read
}

// Record is one object the controller listed.
type Record struct {
	Type     string // empty when no resource type models the object
	Endpoint string // the collection it was listed in, as policy names it
	ImportID string
	Name     string // a hint for a resource label
	Adopt    bool   // reconcile may write it into code if it is unmanaged
	Raw      json.RawMessage
}

// Inventory is every object the controller listed.
type Inventory struct {
	Records   []Record
	NotServed []string // resource types the controller has no endpoint for, sorted
	// Unread is the resource types the controller failed to list, and how. A
	// missing record of one proves nothing.
	Unread map[string]string
	// Extra is kept apart from Records, so none of it is adopted or seen as deleted.
	Extra map[string]Collection
}

// Find returns the listed object a managed resource of type typ and import id
// refers to, whatever type its record now matches.
func (inv Inventory) Find(typ, importID string) (Record, bool) {
	p, _ := policy.For(typ)
	for _, r := range inv.Records {
		if r.Endpoint == p.Endpoint && r.ImportID == importID {
			return r, true
		}
	}
	return Record{}, false
}

// reader is the state of one Read.
type reader struct {
	Client
	managed []string
	inv     Inventory
	servers []string // ids of the WireGuard server networks
}

// Read lists every collection. managed is the resource types the module has: one
// whose endpoint is not served is an error. A ServerError leaves only the types
// of its collection unread. Any other failure outside Extra, a done context, or
// one listing the networks returns no inventory.
func (c Client) Read(ctx context.Context, managed []string) (Inventory, error) {
	r := reader{Client: c, managed: managed}
	// The networks lead to the WireGuard peers. They go first, so that a broken
	// controller fails here and not after the retries of every collection.
	endpoints := []string{networksEndpoint}
	byEndpoint := map[string][]policy.Policy{}
	for _, typ := range policy.Types() {
		p, _ := policy.For(typ)
		if typ == peersType {
			continue // listed per server, once the networks are known
		}
		if byEndpoint[p.Endpoint] == nil && p.Endpoint != networksEndpoint {
			endpoints = append(endpoints, p.Endpoint)
		}
		byEndpoint[p.Endpoint] = append(byEndpoint[p.Endpoint], p)
	}
	for _, endpoint := range endpoints {
		if err := r.read(ctx, endpoint, byEndpoint[endpoint], ""); err != nil {
			return Inventory{}, err
		}
	}
	peers, _ := policy.For(peersType)
	if slices.Contains(r.inv.NotServed, "unifi_network") {
		if err := r.notServed([]policy.Policy{peers}, r.path(networksEndpoint, "")); err != nil {
			return Inventory{}, err
		}
	}
	for _, id := range r.servers {
		if err := r.read(ctx, peers.Endpoint, []policy.Policy{peers}, id); err != nil {
			return Inventory{}, err
		}
	}
	for _, endpoint := range c.Extra {
		if err := r.readExtra(ctx, endpoint); err != nil {
			return Inventory{}, err
		}
	}
	slices.Sort(r.inv.NotServed)
	r.inv.NotServed = slices.Compact(r.inv.NotServed)
	return r.inv, nil
}

func (r *reader) path(endpoint, networkID string) string {
	site := url.PathEscape(r.Site)
	if strings.HasPrefix(endpoint, "v2/") || strings.HasPrefix(endpoint, "api/") {
		path := strings.NewReplacer("{site}", site, "{network_id}", url.PathEscape(networkID)).Replace(endpoint)
		if networkID != "" {
			path += "?networkId=" + url.QueryEscape(networkID)
		}
		return path
	}
	return "api/s/" + site + "/" + endpoint
}

func (r *reader) notServed(types []policy.Policy, path string) error {
	for _, p := range types {
		if slices.Contains(r.managed, p.Type) {
			return fmt.Errorf("GET %s: not served by the controller, but the module manages %s", path, p.Type)
		}
		r.inv.NotServed = append(r.inv.NotServed, p.Type)
	}
	return nil
}

// read lists one collection and records its objects.
func (r *reader) read(ctx context.Context, endpoint string, types []policy.Policy, networkID string) error {
	path := r.path(endpoint, networkID)
	var body json.RawMessage
	if err := r.API.Do(ctx, http.MethodGet, path, nil, &body); err != nil {
		if r.NotFound != nil && r.NotFound(err) {
			return r.notServed(types, path)
		}
		err = fmt.Errorf("GET %s: %w", path, err)
		var failed *ServerError
		if !errors.As(err, &failed) || endpoint == networksEndpoint || ctx.Err() != nil {
			return err
		}
		r.unread(types, err)
		return nil
	}
	items, err := decode(endpoint, body)
	if err != nil {
		err = fmt.Errorf("GET %s: %w", path, err)
		if !errors.Is(err, errPartial) || endpoint == networksEndpoint {
			return err
		}
		r.unread(types, err)
		return nil
	}
	if endpoint == settingsEndpoint {
		if err := r.addSettings(items); err != nil {
			return fmt.Errorf("GET %s: %w", path, err)
		}
		return nil
	}
	for _, raw := range items {
		if err := r.add(endpoint, types, networkID, raw); err != nil {
			return fmt.Errorf("GET %s: %w", path, err)
		}
	}
	return nil
}

// unread notes why types could not be listed.
func (r *reader) unread(types []policy.Policy, err error) {
	if r.inv.Unread == nil {
		r.inv.Unread = map[string]string{}
	}
	for _, p := range types {
		r.inv.Unread[p.Type] = err.Error()
	}
}

// NormalizeMAC returns mac in lowercase colon-separated form.
func NormalizeMAC(mac string) string {
	return strings.ToLower(strings.ReplaceAll(mac, "-", ":"))
}

// DeviceGone asks for one device. The provider finds a device in the same list
// that Read reads, so a list that lacks one is no second opinion.
func (c Client) DeviceGone(ctx context.Context, mac string) (bool, error) {
	r := reader{Client: c}
	mac = NormalizeMAC(mac)
	path := r.path("stat/device/"+url.PathEscape(mac), "")
	var body json.RawMessage
	err := c.API.Do(ctx, http.MethodGet, path, nil, &body)
	switch {
	case ctx.Err() != nil:
		return false, ctx.Err()
	case err != nil:
		return c.NotFound != nil && c.NotFound(err) || strings.Contains(err.Error(), "api.err.UnknownDevice"), nil
	}
	records, err := decode("stat/device", body)
	gone := err == nil
	for _, record := range records {
		var device struct {
			MAC     string `json:"mac"`
			Adopted *bool  `json:"adopted"`
		}
		// A forgotten device that is still plugged in is listed again, to be adopted.
		readable := json.Unmarshal(record, &device) == nil && strings.EqualFold(device.MAC, mac) && device.Adopted != nil
		gone = gone && readable && !*device.Adopted
	}
	return gone, nil
}

// readExtra lists one Extra endpoint. It fails only when ctx is done.
func (r *reader) readExtra(ctx context.Context, endpoint string) error {
	path := r.path(endpoint, "")
	var body json.RawMessage
	var c Collection
	switch err := r.API.Do(ctx, http.MethodGet, path, nil, &body); {
	case ctx.Err() != nil:
		return fmt.Errorf("GET %s: %w", path, ctx.Err())
	case err != nil && r.NotFound != nil && r.NotFound(err):
		c.NotServed = true
	case err != nil:
		c.Err = fmt.Errorf("GET %s: %w", path, err)
	default:
		if c.Records, err = decode(endpoint, body); err != nil {
			c.Err = fmt.Errorf("GET %s: %w", path, err)
		}
	}
	if r.inv.Extra == nil {
		r.inv.Extra = map[string]Collection{}
	}
	r.inv.Extra[endpoint] = c
	return nil
}

var errPartial = errors.New("the answer is only a part of the list")

// decode returns the records of an answer. Do accepts any 200, and an answer
// taken for an empty list would read as every object deleted.
func decode(endpoint string, body []byte) ([]json.RawMessage, error) {
	if !json.Valid(body) {
		return nil, errors.New("the answer is empty or not JSON")
	}
	var items []json.RawMessage
	switch {
	case endpoint == globalConfigEndpoint:
		var object map[string]any
		if json.Unmarshal(body, &object) != nil || len(object) == 0 || isError(object) {
			return nil, errors.New("the answer is not a configuration object")
		}
		items = []json.RawMessage{body}
	case strings.HasPrefix(endpoint, "v2/"):
		// A bare list: an error or a page of results would be an object.
		if json.Unmarshal(body, &items) != nil || items == nil {
			return nil, errors.New("the answer is not a list")
		}
	default:
		var envelope struct {
			Meta struct {
				RC    string `json:"rc"`
				Count int    `json:"count"` // of all records, where it is given
			} `json:"meta"`
			Data []json.RawMessage `json:"data"`
		}
		if json.Unmarshal(body, &envelope) != nil || envelope.Meta.RC != "ok" || envelope.Data == nil {
			return nil, errors.New("the answer is not a successful list")
		}
		if envelope.Meta.Count > len(envelope.Data) {
			return nil, fmt.Errorf("%w: %d of %d records", errPartial, len(envelope.Data), envelope.Meta.Count)
		}
		items = envelope.Data
	}
	return items, nil
}

func isError(object map[string]any) bool {
	_, meta := object["meta"]
	_, errorCode := object["errorCode"]
	_, code := object["code"]
	_, message := object["message"]
	return meta || errorCode || code && message
}

func (r *reader) add(endpoint string, types []policy.Policy, networkID string, raw json.RawMessage) error {
	var fields map[string]any
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return errors.New("a record is not an object")
	}
	// The type that may adopt wins where two share every record.
	var claim policy.Policy
	for _, p := range types {
		if p.Matches(fields) && (claim.Type == "" || claim.Adoption == policy.Never) {
			claim = p
		}
	}
	record := Record{
		Type:     claim.Type,
		Endpoint: endpoint,
		Adopt:    claim.Type != "" && claim.Adoption == policy.ByReconcile && claim.Adoptable(fields),
		Raw:      raw,
	}
	id := first(fields, "_id", "id")
	switch importID := types[0].ImportID; importID {
	case "{site}":
		record.ImportID, record.Name = r.Site, strings.TrimPrefix(claim.Type, "unifi_")
		if slices.ContainsFunc(r.inv.Records, func(o Record) bool { return o.Endpoint == endpoint }) {
			return errors.New("more than one record for a single object")
		}
	case "{mac}":
		record.ImportID = first(fields, "mac")
	case "{network_id}:{id}":
		if id != "" {
			record.ImportID = networkID + ":" + id
		}
	default:
		record.ImportID = id
	}
	if record.ImportID == "" {
		return fmt.Errorf("a record lacks the field for its import id %s", types[0].ImportID)
	}
	if record.Name == "" {
		record.Name = first(fields, "name", "hostname", "host_name", "key", "_id", "id")
	}
	if endpoint == networksEndpoint && fields["vpn_type"] == "wireguard-server" {
		if id == "" {
			return errors.New("a WireGuard server network has no id")
		}
		r.servers = append(r.servers, id)
	}
	r.inv.Records = append(r.inv.Records, record)
	return nil
}

// The sections of get/setting make up the site's one unifi_setting.
func (r *reader) addSettings(sections []json.RawMessage) error {
	for _, section := range sections {
		var fields map[string]any
		if json.Unmarshal(section, &fields) != nil || fields == nil {
			return errors.New("a record is not an object")
		}
	}
	if len(sections) == 0 {
		return nil
	}
	raw, err := json.Marshal(sections)
	if err != nil {
		return err
	}
	r.inv.Records = append(r.inv.Records, Record{
		Type: "unifi_setting", Endpoint: settingsEndpoint, ImportID: r.Site, Name: "setting", Raw: raw,
	})
	return nil
}

// first returns the first of the keys that holds a non-empty string.
func first(fields map[string]any, keys ...string) string {
	for _, key := range keys {
		if s, _ := fields[key].(string); s != "" {
			return s
		}
	}
	return ""
}
