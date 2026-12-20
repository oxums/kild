package statuspage

import (
	"encoding/xml"
	"sort"
	"strconv"
	"time"
)

type atomFeed struct {
	XMLName xml.Name    `xml:"http://www.w3.org/2005/Atom feed"`
	ID      string      `xml:"id"`
	Title   string      `xml:"title"`
	Updated string      `xml:"updated"`
	Links   []atomLink  `xml:"link"`
	Entries []atomEntry `xml:"entry"`
}

type atomLink struct {
	Rel  string `xml:"rel,attr,omitempty"`
	Href string `xml:"href,attr"`
}

type atomEntry struct {
	ID      string   `xml:"id"`
	Title   string   `xml:"title"`
	Updated string   `xml:"updated"`
	Link    atomLink `xml:"link"`
	Author  string   `xml:"author>name"`
	Content atomText `xml:"content"`
}

type atomText struct {
	Type string `xml:"type,attr"`
	Body string `xml:",chardata"`
}

// Atom is the page's incident updates as an Atom feed, one entry per update,
// newest first. pageURL is the page's absolute address; it is also the feed's
// identity, so moving the page starts a new feed for readers.
func Atom(p *Page, pageURL string, limit int) ([]byte, error) {
	type ev struct {
		in Incident
		u  Update
		n  int
	}
	var evs []ev
	for _, in := range p.Incidents {
		for i, u := range in.Updates {
			evs = append(evs, ev{in, u, len(in.Updates) - 1 - i})
		}
	}
	sort.SliceStable(evs, func(i, j int) bool { return evs[i].u.At.After(evs[j].u.At) })
	if limit > 0 && len(evs) > limit {
		evs = evs[:limit]
	}
	f := atomFeed{
		ID:      pageURL,
		Title:   p.Title,
		Updated: p.UpdatedAt.UTC().Format(time.RFC3339),
		Links:   []atomLink{{Rel: "alternate", Href: pageURL}, {Rel: "self", Href: pageURL + "?format=atom"}},
		Entries: []atomEntry{},
	}
	if len(evs) > 0 {
		f.Updated = evs[0].u.At.UTC().Format(time.RFC3339)
	}
	for _, e := range evs {
		body := e.u.Body
		if body == "" {
			body = statusWord(e.u.Status) + "."
		}
		f.Entries = append(f.Entries, atomEntry{
			ID:      pageURL + "#inc-" + e.in.ID + "-" + strconv.Itoa(e.n),
			Title:   statusWord(e.u.Status) + ": " + e.in.Title,
			Updated: e.u.At.UTC().Format(time.RFC3339),
			Link:    atomLink{Rel: "alternate", Href: pageURL + "#inc-" + e.in.ID},
			Author:  p.Title,
			Content: atomText{Type: "text", Body: body},
		})
	}
	out, err := xml.MarshalIndent(f, "", " ")
	if err != nil {
		return nil, err
	}
	return append([]byte(xml.Header), out...), nil
}
