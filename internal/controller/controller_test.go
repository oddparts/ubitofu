// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"oddparts.dev/ubitofu/internal/policy"
)

var errNotFound = errors.New("not found")

// testAPI does what the SDK's Do does with a GET: a 404 is its own error, and
// nothing else about a 200 is checked.
type testAPI struct{ base string }

func (a testAPI) Do(ctx context.Context, method, path string, _, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, a.base+"/"+path, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return errNotFound
	case resp.StatusCode >= 500:
		return &ServerError{resp.Status}
	case resp.StatusCode != http.StatusOK:
		return errors.New(resp.Status)
	case resp.ContentLength == 0:
		return nil
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	raw, ok := out.(*json.RawMessage)
	if !ok {
		return fmt.Errorf("unexpected %T", out)
	}
	*raw = body
	return nil
}

type answer struct {
	status int
	body   string
}

const (
	v1     = "/api/s/default/"
	v2     = "/v2/api/site/default/"
	peers  = v2 + "wireguard/net-wg/users"
	global = v2 + "global/config/network"
)

func list(records ...string) answer {
	return answer{body: `{"meta":{"rc":"ok"},"data":[` + strings.Join(records, ",") + `]}`}
}

func bare(records ...string) answer { return answer{body: "[" + strings.Join(records, ",") + "]"} }

// emptySite answers every collection with nothing, and one WireGuard server.
func emptySite() map[string]answer {
	answers := map[string]answer{}
	for _, typ := range policy.Types() {
		p, _ := policy.For(typ)
		switch path := strings.ReplaceAll(p.Endpoint, "{site}", "default"); {
		case strings.Contains(path, "{network_id}"):
		case strings.HasPrefix(path, "v2/"):
			answers["/"+path] = bare()
		case strings.HasPrefix(path, "api/"):
			answers["/"+path] = list()
		default:
			answers[v1+path] = list()
		}
	}
	answers[global] = answer{body: `{"mdns_enabled":true}`}
	answers[v1+"rest/networkconf"] = list(`{"_id":"net-wg","purpose":"remote-user-vpn","vpn_type":"wireguard-server"}`)
	answers[peers] = bare()
	return answers
}

func read(t *testing.T, answers map[string]answer, site string, managed ...string) (Inventory, []string, error) {
	t.Helper()
	return readWith(t, answers, Client{Site: site}, managed...)
}

// readWith points client at a fake controller giving answers, and reads it.
func readWith(t *testing.T, answers map[string]answer, client Client, managed ...string) (Inventory, []string, error) {
	t.Helper()
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests = append(requests, req.Method+" "+req.URL.RequestURI())
		a, ok := answers[req.URL.EscapedPath()]
		if !ok {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		if a.status != 0 {
			w.WriteHeader(a.status)
		}
		_, _ = io.WriteString(w, a.body)
	}))
	defer server.Close()
	client.NotFound = func(err error) bool { return errors.Is(err, errNotFound) }
	client.API = testAPI{server.URL}
	inv, err := client.Read(t.Context(), managed)
	return inv, requests, err
}

func TestReadEveryType(t *testing.T) {
	answers := emptySite()
	answers[v1+"rest/networkconf"] = list(
		`{"_id":"n1","name":"lan","purpose":"corporate","attr_no_delete":true,"attr_hidden_id":"LAN"}`,
		`{"_id":"n2","name":"guests","purpose":"guest"}`,
		`{"_id":"n3","name":"uplink","purpose":"wan"}`,
		`{"_id":"net-wg","name":"roaming","purpose":"remote-user-vpn","vpn_type":"wireguard-server"}`,
		`{"_id":"n4","name":"exit","purpose":"vpn-client","vpn_type":"wireguard-client"}`,
		`{"_id":"n5","name":"office","purpose":"site-vpn","vpn_type":"ipsec-vpn"}`,
		`{"_id":"n6","name":"other","purpose":"site-vpn","vpn_type":"openvpn-vpn"}`,
	)
	answers[peers] = bare(`{"_id":"p1","name":"phone"}`)
	answers[v1+"rest/account"] = list(`{"_id":"a1","name":"alice"}`)
	answers[v1+"rest/user"] = list(
		`{"_id":"c1","mac":"00:00:5e:00:53:01","hostname":"printer","fixed_ip":"192.0.2.10"}`,
		`{"_id":"c2","mac":"00:00:5e:00:53:02"}`,
	)
	answers[v1+"stat/device"] = list(`{"_id":"d1","mac":"00:00:5e:00:53:03","name":"switch","adopted":true}`)
	answers[v1+"get/setting"] = list(`{"key":"mgmt","big":9007199254740993}`, `{"key":"ntp"}`)
	answers["/api/self/sites"] = list(`{"_id":"s1","name":"default","attr_no_delete":true}`)
	answers[v2+"bgp/config"] = bare(`{"_id":"b1","enabled":true}`)
	answers[v2+"static-dns"] = bare(`{"_id":"r1","key":"host.example.com","record_type":"A"}`)
	answers[v2+"nat"] = bare(`{"_id":"x1","big":9007199254740993}`)
	// One record for every other type, named after it.
	plain := map[string]string{}
	for _, typ := range policy.Types() {
		p, _ := policy.For(typ)
		path := strings.ReplaceAll(p.Endpoint, "{site}", "default")
		if strings.HasPrefix(path, "v2/") {
			path = "/" + path
		} else {
			path = v1 + path
		}
		record := `{"_id":"` + typ + `","default_zone":false,"predefined":false}`
		if a, ok := answers[path]; ok && a == list() {
			answers[path], plain[typ] = list(record), typ
		} else if ok && a == bare() {
			answers[path], plain[typ] = bare(record), typ
		}
	}

	inv, _, err := read(t, answers, "default")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	seen := map[string]bool{}
	for _, r := range inv.Records {
		seen[r.Type] = true
		if r.ImportID != r.Type && plain[r.Type] == "" {
			got = append(got, fmt.Sprintf("%s %s %s %t", r.Type, r.ImportID, r.Name, r.Adopt))
		}
	}
	want := []string{
		" n6 other false",
		"unifi_bgp default bgp true",
		"unifi_client 00:00:5e:00:53:01 printer true",
		"unifi_client 00:00:5e:00:53:02 c2 false",
		"unifi_device 00:00:5e:00:53:03 switch true",
		"unifi_dns_record r1 host.example.com true",
		"unifi_global_config_network default global_config_network false",
		"unifi_nat x1 x1 true",
		"unifi_network n1 lan true",
		"unifi_network n2 guests true",
		"unifi_radius_user a1 alice true",
		"unifi_setting default setting false",
		"unifi_site s1 default false",
		"unifi_site_to_site_vpn n5 office true",
		"unifi_vpn_client n4 exit true",
		"unifi_vpn_server net-wg roaming true",
		"unifi_wan n3 uplink true",
		"unifi_wireguard_peer net-wg:p1 phone true",
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("records:\n%s", strings.Join(got, "\n"))
	}
	for _, typ := range policy.Types() {
		// Another type has the records of these two.
		if !seen[typ] && typ != "unifi_account" && typ != "unifi_firewall_policy_order" {
			t.Errorf("%s: no record", typ)
		}
	}
	for _, id := range [][2]string{{"unifi_account", "a1"}, {"unifi_wan", "n1"}, {"unifi_network", "n6"}} {
		if _, ok := inv.Find(id[0], id[1]); !ok {
			t.Errorf("Find(%s, %s): not found", id[0], id[1])
		}
	}
	if _, ok := inv.Find("unifi_wlan", "n1"); ok {
		t.Error("Find looked outside the type's collection")
	}
	for _, typ := range []string{"unifi_nat", "unifi_setting"} {
		i := slices.IndexFunc(inv.Records, func(r Record) bool { return r.Type == typ })
		if !strings.Contains(string(inv.Records[i].Raw), "9007199254740993") {
			t.Errorf("%s lost a number: %s", typ, inv.Records[i].Raw)
		}
	}
}

func TestReadFails(t *testing.T) {
	const marker = "s3cr3t"
	wlan, nat := v1+"rest/wlanconf", v2+"nat"
	for name, tc := range map[string]struct {
		path string
		answer
	}{
		"refused":              {wlan, answer{status: 403, body: marker}},
		"networks fail":        {v1 + "rest/networkconf", answer{status: 503, body: marker}},
		"v1 error":             {wlan, answer{body: `{"meta":{"rc":"error","msg":"s3cr3t"},"data":[]}`}},
		"v1 no envelope":       {wlan, bare()},
		"v1 no data":           {wlan, answer{body: `{"meta":{"rc":"ok"}}`}},
		"v1 null data":         {wlan, answer{body: `{"meta":{"rc":"ok"},"data":null}`}},
		"v1 truncated":         {wlan, answer{body: `{"meta":{"rc":"ok"},"data":[{"_id":"s3cr3t"}`}},
		"v1 not an object":     {wlan, list(`"s3cr3t"`)},
		"v1 null record":       {wlan, list(`null`)},
		"v1 no id":             {wlan, list(`{"name":"s3cr3t"}`)},
		"empty":                {nat, answer{}},
		"HTML":                 {nat, answer{body: "<html>s3cr3t"}},
		"null":                 {nat, answer{body: "null"}},
		"v2 error":             {nat, answer{body: `{"code":"x","message":"s3cr3t","errorCode":400}`}},
		"v1 error on v2":       {nat, answer{body: `{"meta":{"rc":"error"},"data":[]}`}},
		"page of results":      {nat, answer{body: `{"data":[],"total_element_count":900}`}},
		"object error":         {global, answer{body: `{"code":"x","message":"s3cr3t"}`}},
		"object empty":         {global, answer{body: `{}`}},
		"object list":          {global, bare()},
		"two singletons":       {v2 + "bgp/config", bare(`{"_id":"1"}`, `{"_id":"2"}`)},
		"setting not object":   {v1 + "get/setting", list(`"s3cr3t"`)},
		"client without a mac": {v1 + "rest/user", list(`{"_id":"s3cr3t"}`)},
		"peer without an id":   {peers, bare(`{"name":"s3cr3t"}`)},
	} {
		t.Run(name, func(t *testing.T) {
			answers := emptySite()
			answers[tc.path] = tc.answer
			inv, _, err := read(t, answers, "default")
			if err == nil {
				t.Fatal("no error")
			}
			if want := "GET " + strings.TrimPrefix(tc.path, "/"); !strings.HasPrefix(err.Error(), want) {
				t.Errorf("error %q does not start %q", err, want)
			}
			if strings.Contains(err.Error(), marker) {
				t.Errorf("error repeats the answer: %q", err)
			}
			if inv.Records != nil || inv.NotServed != nil {
				t.Errorf("partial inventory: %v", inv)
			}
		})
	}
}

func TestReadServerError(t *testing.T) {
	for path, want := range map[string][]string{
		v2 + "firewall-policies": {"unifi_firewall_policy", "unifi_firewall_policy_order"},
		v1 + "rest/account":      {"unifi_account", "unifi_radius_user"},
		v1 + "get/setting":       {"unifi_setting"},
		peers:                    {"unifi_wireguard_peer"},
	} {
		answers := emptySite()
		answers[path] = answer{status: 500, body: "s3cr3t"}
		answers[v1+"rest/wlanconf"] = list(`{"_id":"w1","name":"home"}`)
		inv, _, err := read(t, answers, "default", want...)
		if err != nil {
			t.Fatal(err)
		}
		why := inv.Unread[want[0]]
		if !slices.Equal(slices.Sorted(maps.Keys(inv.Unread)), want) || !strings.HasPrefix(why, "GET "+path[1:]) ||
			!strings.HasSuffix(why, ": the controller answered 500 Internal Server Error") {
			t.Errorf("%s: unread %v", path, inv.Unread)
		}
		if _, ok := inv.Find("unifi_wlan", "w1"); !ok {
			t.Errorf("%s: the other types were not read", path)
		}
	}
}

// A list that says it holds more records than it gives proves nothing missing.
func TestReadPartOfAList(t *testing.T) {
	answers := emptySite()
	answers[v1+"stat/device"] = answer{body: `{"meta":{"rc":"ok","count":2},"data":[{"_id":"d1","mac":"aa:bb:cc:00:00:01"}]}`}
	answers[v1+"rest/wlanconf"] = answer{body: `{"meta":{"rc":"ok","count":1},"data":[{"_id":"w1","name":"home"}]}`}
	inv, _, err := read(t, answers, "default", "unifi_device", "unifi_wlan")
	if err != nil || len(inv.Unread) != 1 || !strings.Contains(inv.Unread["unifi_device"], "1 of 2 records") {
		t.Errorf("unread %v, %v", inv.Unread, err)
	}
	answers[v1+"rest/networkconf"] = answer{body: `{"meta":{"rc":"ok","count":2},"data":[]}`}
	if _, _, err := read(t, answers, "default"); err == nil {
		t.Error("read on from half of the networks")
	}
}

// Every failure costs the client's retries, so a broken controller gets one.
func TestReadStopsAtABrokenController(t *testing.T) {
	answers := emptySite()
	for path := range answers {
		answers[path] = answer{status: 502}
	}
	if _, asked, err := read(t, answers, "default"); err == nil || len(asked) != 1 {
		t.Errorf("asked for %v: %v", asked, err)
	}
}

func TestReadNotServed(t *testing.T) {
	gone := answer{status: 404}
	for name, tc := range map[string]struct {
		path      string
		notServed []string
	}{
		"one type":   {v2 + "nat", []string{"unifi_nat"}},
		"shared":     {v1 + "rest/account", []string{"unifi_account", "unifi_radius_user"}},
		"one server": {peers, []string{"unifi_wireguard_peer"}},
		"networks": {v1 + "rest/networkconf", []string{
			"unifi_network", "unifi_site_to_site_vpn", "unifi_vpn_client", "unifi_vpn_server", "unifi_wan",
			"unifi_wireguard_peer",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			answers := emptySite()
			answers[tc.path] = gone
			inv, _, err := read(t, answers, "default", "unifi_wlan")
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(inv.NotServed, tc.notServed) {
				t.Errorf("not served %v, want %v", inv.NotServed, tc.notServed)
			}
			for _, typ := range tc.notServed {
				_, _, err := read(t, answers, "default", typ)
				if err == nil || !strings.HasPrefix(err.Error(), "GET ") || !strings.HasSuffix(err.Error(), "manages "+typ) {
					t.Errorf("managing %s: %v", typ, err)
				}
			}
		})
	}
}

func TestReadEscapes(t *testing.T) {
	answers := map[string]answer{}
	for path, a := range emptySite() {
		answers[strings.Replace(path, "/default", "/a%2Fb%3F", 1)] = a
	}
	site := "/v2/api/site/a%2Fb%3F/"
	answers["/api/s/a%2Fb%3F/rest/networkconf"] = list(`{"_id":"w/g","vpn_type":"wireguard-server"}`)
	answers[site+"wireguard/w%2Fg/users"] = bare()
	_, requests, err := read(t, answers, "a/b?")
	if err != nil {
		t.Fatal(err)
	}
	if want := "GET " + site + "wireguard/w%2Fg/users?networkId=w%2Fg"; !slices.Contains(requests, want) {
		t.Errorf("no %q in %v", want, requests)
	}
}

func TestReadCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := Client{API: testAPI{"http://192.0.2.1"}, Site: "default"}.Read(ctx, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

// cancelOn cancels the run as it asks for path.
type cancelOn struct {
	Doer
	path   string
	cancel context.CancelFunc
}

func (c *cancelOn) Do(ctx context.Context, method, path string, body, out any) error {
	if path == c.path {
		c.cancel()
	}
	return c.Doer.Do(ctx, method, path, body, out)
}

func TestReadExtra(t *testing.T) {
	const v1Extra, v2Extra = "rest/channelplan", "v2/api/site/{site}/trafficrules"
	for name, tc := range map[string]struct {
		endpoint, path string
		answer
		records   int
		notServed bool
		err       string
	}{
		"v1":       {v1Extra, v1 + v1Extra, list(`{"_id":"1"}`), 1, false, ""},
		"v2":       {v2Extra, v2 + "trafficrules", bare(`{"_id":"1"}`, `{"_id":"2"}`), 2, false, ""},
		"empty":    {v2Extra, v2 + "trafficrules", bare(), 0, false, ""},
		"404":      {v2Extra, v2 + "trafficrules", answer{status: 404}, 0, true, ""},
		"503":      {v1Extra, v1 + v1Extra, answer{status: 503}, 0, false, "503"},
		"rc error": {v1Extra, v1 + v1Extra, answer{body: `{"meta":{"rc":"error"},"data":[]}`}, 0, false, "not a successful list"},
		"not JSON": {v2Extra, v2 + "trafficrules", answer{body: "<html>"}, 0, false, "not JSON"},
	} {
		t.Run(name, func(t *testing.T) {
			answers := emptySite()
			plain, _, err := read(t, answers, "default")
			if err != nil {
				t.Fatal(err)
			}
			answers[tc.path] = tc.answer
			inv, _, err := readWith(t, answers, Client{Site: "default", Extra: []string{tc.endpoint}})
			if err != nil {
				t.Fatal(err)
			}
			got, listed := inv.Extra[tc.endpoint]
			if !listed || len(got.Records) != tc.records || got.NotServed != tc.notServed {
				t.Errorf("collection %+v, listed %t", got, listed)
			}
			switch want := "GET " + strings.TrimPrefix(tc.path, "/") + ": "; {
			case tc.err == "":
				if got.Err != nil {
					t.Errorf("error %v", got.Err)
				}
			case got.Err == nil || !strings.HasPrefix(got.Err.Error(), want) || !strings.Contains(got.Err.Error(), tc.err):
				t.Errorf("error %v, want %s...%s", got.Err, want, tc.err)
			}
			if len(inv.Records) != len(plain.Records) || !slices.Equal(inv.NotServed, plain.NotServed) {
				t.Errorf("an extra listing changed the records %v or types %v", inv.Records, inv.NotServed)
			}
		})
	}
}

func TestReadExtraCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	api := &cancelOn{path: "api/s/default/rest/channelplan", cancel: cancel}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.WriteString(w, emptySite()[req.URL.EscapedPath()].body)
	}))
	defer server.Close()
	api.Doer = testAPI{server.URL}
	inv, err := Client{API: api, Site: "default", Extra: []string{"rest/channelplan"}}.Read(ctx, nil)
	if !errors.Is(err, context.Canceled) || inv.Records != nil || inv.Extra != nil {
		t.Fatalf("got %v, %v", inv, err)
	}
}
