package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/internal/jobs"
	"github.com/colespringer/waxflow/internal/outshape"
	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/internal/timeline"
	"github.com/colespringer/waxflow/source"
	"github.com/colespringer/waxflow/waxerr"
)

// jsonTag returns a struct field's json name, ignoring options.
func jsonTag(f reflect.StructField) string {
	tag := f.Tag.Get("json")
	if tag == "" || tag == "-" {
		return ""
	}
	if i := strings.IndexByte(tag, ','); i >= 0 {
		tag = tag[:i]
	}
	return tag
}

// fieldsByJSONTag maps t's fields by json name, an embedded struct's among
// them, as encoding/json flattens it.
func fieldsByJSONTag(t reflect.Type) map[string]reflect.StructField {
	out := map[string]reflect.StructField{}
	for _, f := range reflect.VisibleFields(t) {
		if tag := jsonTag(f); tag != "" && !f.Anonymous {
			out[tag] = f
		}
	}
	return out
}

// zeroFields lists the fields of the struct v that hold their zero value, an
// embedded struct's by field rather than as one.
func zeroFields(v reflect.Value) []reflect.StructField {
	var out []reflect.StructField
	for _, f := range reflect.VisibleFields(v.Type()) {
		if !f.Anonymous && v.FieldByIndex(f.Index).IsZero() {
			out = append(out, f)
		}
	}
	return out
}

// TestJobRequestGuardsFlattenEmbeddedFields: the guards below see a field an
// embedded struct promotes, as encoding/json does, so a key reached through
// one is checked like any other.
func TestJobRequestGuardsFlattenEmbeddedFields(t *testing.T) {
	type inner struct {
		B int `json:"b"`
	}
	type probe struct {
		A int `json:"a"`
		inner
	}
	typ := reflect.TypeFor[probe]()
	if got := slices.Sorted(maps.Keys(fieldsByJSONTag(typ))); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("fieldsByJSONTag sees %v, want [a b]", got)
	}
	if got := jsonTags(typ); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("jsonTags sees %v, want [a b]", got)
	}
	var names []string
	for _, f := range zeroFields(reflect.ValueOf(probe{A: 1})) {
		names = append(names, f.Name)
	}
	if !slices.Equal(names, []string{"B"}) {
		t.Errorf("zeroFields names %v, want [B]", names)
	}
}

// TestJobRequestHasNoShadowedKeys: neither job type repeats a key of the
// shape it embeds. encoding/json takes the shallower field, so a leftover one
// would hide the embedded key without an error.
func TestJobRequestHasNoShadowedKeys(t *testing.T) {
	shape := fieldsByJSONTag(reflect.TypeFor[outshape.Params]())
	for _, typ := range []reflect.Type{reflect.TypeFor[jobs.Request](), reflect.TypeFor[jobRequest]()} {
		for f := range typ.Fields() {
			if _, ok := shape[jsonTag(f)]; ok && !f.Anonymous {
				t.Errorf("%s.%s repeats the json key %q of outshape.Params", typ, f.Name, jsonTag(f))
			}
		}
	}
}

// TestJobRequestCoverage pins jobRequest (the wire body) against jobs.Request
// (the domain type) so the two cannot drift, matching on json tag because the
// Go names may differ (MemberTitles vs Titles).
//
// It is a coverage test with an exemption list rather than a bijection, and
// that distinction is the point. The two types are not field-for-field
// duplicates: jobs.Request carries SourceID and jobRequest must not, because
// its absence from the wire type is exactly what stops a client forging the
// identity pin that signed URLs rest on. A bijection test would fail on day one,
// and the obvious way to make it pass is to add SourceID to jobRequest, which
// silently converts that guarantee into a client-settable field. So the
// exemption is explicit and carries its reason.
func TestJobRequestCoverage(t *testing.T) {
	// Domain fields with no wire counterpart, and why.
	exempt := map[string]string{
		"sourceId": "server-computed from the resolved source; a client-settable " +
			"identity pin would defeat the source-changed guarantee",
		"sourceIds": "the same pin, per merge member. Exempt for exactly the reason sourceId " +
			"is, and it is the reason that carries across rather than the field: a client that " +
			"could name its members' identities could name the ones it wished were true, so a " +
			"merge would concatenate whatever it was handed and call it unchanged",
		"spans": "a timeline-job field, set from the windows and crossfades of the " +
			"POST /hls/timeline body's members, not from the /jobs body: a timeline is not a " +
			"/jobs type",
		"pieces": "a split's per-piece number and title, server-set: from the body's titles, " +
			"or from the sheet a cue names. A body may not send them, so a job's numbering is " +
			"one the daemon derived",
		"trackTotal": "a split's TRACKTOTAL, server-set for the reason pieces is: the number of " +
			"pieces, or the sheet's track count",
	}

	// Wire fields with no domain counterpart, and why. This direction needs
	// its own list because it is the opposite failure: the map above is
	// "the domain has a field the wire cannot set", this one is "the wire
	// takes a field the domain never sees", which is normally a value
	// silently dropped and occasionally, as here, a value resolved into a
	// different one.
	wireOnly := map[string]string{
		"cue": "resolved into cuts and skip at creation, so it is consumed rather than dropped. " +
			"The sheet deliberately does not reach the job: a job is its cut points, and " +
			"carrying the reference would let an edit to the sheet between creation and " +
			"execution change what the 201 accepted",
	}

	wire := fieldsByJSONTag(reflect.TypeFor[jobRequest]())
	domain := fieldsByJSONTag(reflect.TypeFor[jobs.Request]())

	for tag, df := range domain {
		wf, ok := wire[tag]
		if !ok {
			if _, allowed := exempt[tag]; !allowed {
				t.Errorf("jobs.Request.%s (json %q) has no jobRequest field and is not exempt; "+
					"add it to the wire type or exempt it with a reason", df.Name, tag)
			}
			continue
		}
		if _, allowed := exempt[tag]; allowed {
			t.Errorf("json %q is exempt but present on jobRequest; the exemption is now a lie", tag)
		}
		// The wire type is plain (string) where the domain type may be named
		// (jobs.Type), so require convertibility and an identical kind rather
		// than identical types: that still catches an int/string drift.
		if wf.Type.Kind() != df.Type.Kind() || !wf.Type.ConvertibleTo(df.Type) {
			t.Errorf("jobRequest.%s is %s but jobs.Request.%s is %s (json %q)",
				wf.Name, wf.Type, df.Name, df.Type, tag)
		}
	}
	for tag, wf := range wire {
		if _, ok := domain[tag]; ok {
			if _, only := wireOnly[tag]; only {
				t.Errorf("json %q is exempt as wire-only but jobs.Request has it; the exemption is now a lie", tag)
			}
			continue
		}
		if _, allowed := wireOnly[tag]; !allowed {
			t.Errorf("jobRequest.%s (json %q) has no jobs.Request field: it would be silently dropped; "+
				"add it to the domain type or exempt it with a reason", wf.Name, tag)
		}
	}

	// requestFrom must copy every mapped field; a zero in the projection of a
	// fully populated body is a forgotten assignment.
	for _, f := range zeroFields(reflect.ValueOf(*requestFrom(populatedJobRequest()))) {
		if _, allowed := exempt[jsonTag(f)]; allowed {
			continue // filled by the caller from the resolved source, not the body
		}
		t.Errorf("requestFrom leaves %s zero for a fully populated body", f.Name)
	}

	// A split's titles name its pieces, never its members.
	split := populatedJobRequest()
	split.Type = "split"
	req := requestFrom(split)
	if len(req.MemberTitles) != 0 || len(req.Pieces) != len(split.Titles) || req.Pieces[0].Title != split.Titles[0] {
		t.Errorf("a split's titles map to member titles %q and pieces %+v, want pieces alone", req.MemberTitles, req.Pieces)
	}
}

// populatedJobRequest is a wire body with every field set. It is a function,
// not a literal repeated per test, because the exhaustiveness guard below must
// check the very value TestJobRequestCoverage uses: a second copy would let the
// guard pass while the literal it claims to guard went stale.
func populatedJobRequest() jobRequest {
	// Deliberately not a request any type would be accepted with: it carries
	// every field at once, which no job may. What it checks is the mapping,
	// and a body missing a field checks the mapping of that field not at all.
	return jobRequest{
		Type: "transcode", Src: "x", Srcs: []source.Ref{"x"}, Titles: []string{"x"}, Cuts: []int64{1}, Skip: []int{0}, Cue: "x",
		Params: outshape.Params{
			Format: "x", Container: "x",
			Rate: 1, Channels: 1, Bits: 1, Bitrate: 1, HEv2: true, VorbisQuality: 4,
			FLACLevel: 1, WavPackLevel: 1, APELevel: 1000,
		},
		Gain: "x", Loudness: "x",
		Silence: true, SilenceThresholdDB: -60, SilenceMinSeconds: 0.25,
	}
}

// TestJobRequestPopulatedIsExhaustive guards the guard: populatedJobRequest
// only proves anything if it sets every wire field, so a field added to
// jobRequest without being added there would be silently untested.
func TestJobRequestPopulatedIsExhaustive(t *testing.T) {
	for _, f := range zeroFields(reflect.ValueOf(populatedJobRequest())) {
		t.Errorf("the populated jobRequest literal leaves %s zero, so TestJobRequestCoverage "+
			"does not actually check its mapping", f.Name)
	}
}

// TestJobSpansRoundTrip: a timeline job carries its members' windows and fades,
// and no list at all where none has either.
func TestJobSpansRoundTrip(t *testing.T) {
	refs := []source.Ref{"a", "b", "c"}
	for _, members := range [][]timeline.Member{
		{{Src: "a"}, {Src: "b"}, {Src: "c"}},
		{{Src: "a", From: 10, To: 20}, {Src: "b"}, {Src: "c"}},
		{{Src: "a"}, {Src: "b", CrossfadeSeconds: 6}, {Src: "c"}},
		{{Src: "a", From: 10, CrossfadeSeconds: 0.5}, {Src: "b", To: 7}, {Src: "c"}},
	} {
		spans := jobSpans(members)
		if plain := !slices.ContainsFunc(members, func(m timeline.Member) bool { return m != timeline.Member{Src: m.Src} }); plain != (spans == nil) {
			t.Errorf("%+v ride a job as %+v", members, spans)
		}
		if got, err := membersFromJob(refs, spans); err != nil || !slices.Equal(got, members) {
			t.Errorf("%+v came back from the job as %+v, %v", members, got, err)
		}
	}
}

// TestJobSpansAreCheckedAgain: job.json is durable state a hand edit can reach,
// so its spans are validated on the way back into the mint. A negative To must
// fail the job rather than slide into SpanTrack's ToEnd, and so must a list that
// is not one per member, which would window the wrong ones.
func TestJobSpansAreCheckedAgain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		spans []jobs.MemberSpan
	}{
		{"fewer spans than members", []jobs.MemberSpan{{From: 1}}},
		{"more spans than members", []jobs.MemberSpan{{}, {}, {}}},
		{"a negative To", []jobs.MemberSpan{{From: 10, To: -1}, {}}},
		{"an end before its start", []jobs.MemberSpan{{From: 20, To: 10}, {}}},
		{"a negative fade", []jobs.MemberSpan{{CrossfadeSeconds: -1}, {}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := membersFromJob([]source.Ref{"a", "b"}, tc.spans); waxerr.CodeOf(err) != waxerr.CodeInvalidRequest {
				t.Fatalf("membersFromJob(%+v) = %+v, %v, want a loud invalid-request", tc.spans, got, err)
			}
		})
	}
}

// TestATimelineJobWithNoMembersFails: a job.json whose srcs were edited away
// fails its job, as an empty body fails its request. The runner has no recover,
// and requeues what it did not finish, so a panic here would meet the daemon
// again at every start.
func TestATimelineJobWithNoMembersFails(t *testing.T) {
	s, _ := timelineSourcesEnv(t)
	if tl, err := s.mintTimelineJob(t.Context(), nil, nil, nil); waxerr.CodeOf(err) != waxerr.CodeInvalidRequest {
		t.Fatalf("minting no members = %+v, %v, want an invalid-request", tl, err)
	}
}

// countingResolver hands out real files and reports how many of the ones it
// has already handed out are still open.
//
// It asks the only question a closed file answers differently: a read. There
// is no Close hook to count on (source.File wraps an *os.File and closes it
// directly), and counting the process's descriptors would be both unportable
// and a race to sample. A read is neither.
type countingResolver struct {
	next source.Resolver
	out  []*source.File
	// peak is the most previously-resolved members found still open at any one
	// resolve: the caller's own high-water mark, sampled at a point the caller
	// necessarily passes through rather than from a racing goroutine.
	peak int
}

func (c *countingResolver) Resolve(ctx context.Context, ref string) (*source.File, error) {
	if n := c.live(); n > c.peak {
		c.peak = n
	}
	f, err := c.next.Resolve(ctx, ref)
	if err != nil {
		return nil, err
	}
	c.out = append(c.out, f)
	return f, nil
}

func (c *countingResolver) live() int {
	n := 0
	var b [1]byte
	for _, f := range c.out {
		if _, err := f.ReadAt(b[:], 0); !errors.Is(err, os.ErrClosed) {
			n++
		}
	}
	return n
}

// TestValidateMergeHoldsOneMemberAtATime pins that accepting a merge costs one
// descriptor at a time rather than one per member.
//
// This is the path resolveTimelineMembers' own comment argues against: a
// thousand-member queue is a thousand descriptors against a default limit of
// 1024, and eagerly holding them is what Concat exists not to do. Creation is
// where it would hurt most, because the measure pass is the slow part, so the
// handles would be held for the whole of it. runMerge already opens one member
// at a time and proves that is all a merge needs.
//
// The assertion is on the resolver rather than on the descriptor count because
// the invariant is about what this function holds, not about what the process
// happens to have open.
func TestValidateMergeHoldsOneMemberAtATime(t *testing.T) {
	root := t.TempDir()
	wav, err := os.ReadFile(testutil.PkgFile("..", "testdata", "sine-s16.wav"))
	if err != nil {
		t.Fatal(err)
	}
	// Each member is a distinct size, which is what makes it a distinct
	// identity: an identity is size plus mtime, so same-sized copies written in
	// one go collide, and the memo behind trackFor would then answer three of
	// the four for free. The padding rides past the RIFF chunk size, so the
	// audio is unchanged and only the identity moves.
	var refs []source.Ref
	for i := range 4 {
		name := fmt.Sprintf("m%d.wav", i)
		if err := os.WriteFile(filepath.Join(root, name), append(slices.Clone(wav), make([]byte, i)...), 0o644); err != nil {
			t.Fatal(err)
		}
		refs = append(refs, source.Ref("lib/"+name))
	}
	roots, err := source.OpenRoots([]source.Root{{Name: "lib", Path: root}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer roots.Close()

	counting := &countingResolver{next: roots}
	s, err := New(Config{
		Addr:     "127.0.0.1:0",
		APIKeys:  []string{"k"},
		Resolver: counting,
		CacheDir: t.TempDir(),
		Version:  "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	body := jobRequest{Type: "merge", Srcs: refs, Params: outshape.Params{Format: "flac"}}
	req, err := s.validateJobRequest(context.Background(), body)
	if err != nil {
		t.Fatal(err)
	}
	if counting.peak != 0 {
		t.Errorf("validating a %d-member merge held %d earlier members open while resolving the next; "+
			"it must hold one at a time, or a thousand-member queue is a thousand descriptors",
			len(refs), counting.peak)
	}
	// The handles are scaffolding, and dropping them must not have dropped what
	// they were opened for: the identity pins are the merge's source-changed
	// guarantee, and they must still be every member's, in order.
	if len(req.SourceIDs) != len(refs) {
		t.Fatalf("the merge pinned %d identities, want %d", len(req.SourceIDs), len(refs))
	}
	seen := map[string]bool{}
	for i, id := range req.SourceIDs {
		if id == "" {
			t.Fatalf("member %d pinned no identity", i)
		}
		seen[id] = true
	}
	if len(seen) != len(refs) {
		t.Errorf("the %d members pinned %d distinct identities; the order or the mapping is wrong",
			len(refs), len(seen))
	}
	if !slices.Equal(req.Srcs, refs) {
		t.Errorf("the merge's members are %v, want %v in order", req.Srcs, refs)
	}
}
