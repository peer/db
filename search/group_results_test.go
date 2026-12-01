package search_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gitlab.com/tozd/identifier"

	internalSearch "gitlab.com/peerdb/peerdb/internal/search"
	"gitlab.com/peerdb/peerdb/search"
)

// sortKey builds the indexed "en" toPathSortKey value for a value at idPath whose display path is disp,
// matching what the converter stamps: the display path, then SortKeySeparator, then the id chain encoded by
// EncodeSortKeyPath. ElasticSearch folds the display half via the keyword normalizer; the hex id half survives.
func sortKey(disp, idPath string) map[string][]string {
	return map[string][]string{"en": {disp + internalSearch.SortKeySeparator + internalSearch.EncodeSortKeyPath(idPath)}}
}

// hierRef builds an indexed ref rel record for a value at a hierarchy path. toPath is
// "<prop>:<root>/.../<value>" and disp is the matching display labels joined by the null byte.
//
//nolint:exhaustruct_v5
func hierRef(prop, to identifier.Identifier, toPath, disp string, isLeaf bool) internalSearch.RelClaim {
	target := to
	return internalSearch.RelClaim{
		ClaimType:     internalSearch.ClaimTypeRef,
		Prop:          prop,
		To:            &target,
		ToPath:        []string{toPath},
		ToPathSortKey: sortKey(disp, toPath),
		IsLeaf:        isLeaf,
	}
}

// flatRef builds an indexed ref rel record for a flat value (one in no value hierarchy), with the
// self path the indexer stamps onto such a value ("__SELF__:<value>") and a sort key carrying disp.
func flatRef(prop, to identifier.Identifier, disp string) internalSearch.RelClaim {
	record := refRecord(prop, to, nil)
	record.ToPathSortKey = sortKey(disp, internalSearch.SelfHierarchyPathPrefix+to.String())
	return record
}

// idClaimsDoc builds a Document with the given ID and claims and nothing else. Unlike claimsDoc it
// takes the ID directly instead of hashing a seed string.
func idClaimsDoc(id identifier.Identifier, claims internalSearch.ClaimTypes) internalSearch.Document {
	return internalSearch.Document{
		ID:              id,
		Display:         nil,
		DisplaySort:     nil,
		Text:            nil,
		Time:            nil,
		LastUpdated:     nil,
		Counts:          internalSearch.Counts{References: nil, Claims: nil, Score: nil},
		Claims:          claims,
		ReadableByRoles: nil,
		ReadableByUsers: nil,
	}
}

func hierDoc(id identifier.Identifier, rels []internalSearch.RelClaim) internalSearch.Document {
	return idClaimsDoc(id, internalSearch.ClaimTypes{ //nolint:exhaustruct_v5
		Rel: rels,
	})
}

// leafIDs collects the IDs of the leaf (non-group) results directly under a group node.
func leafIDs(group []search.Result) []string {
	ids := make([]string, 0, len(group))
	for _, r := range group {
		if r.Group == nil {
			ids = append(ids, r.ID)
		}
	}
	return ids
}

func TestResultsGetGroupedIntegration(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	esClient, getSearchService, index := initES(t)

	loc := identifier.From("locationProp")
	eu := identifier.From("europe")
	paris := identifier.From("paris")
	berlin := identifier.From("berlin")
	docA := identifier.From("docA") // in Paris.
	docB := identifier.From("docB") // in Berlin.
	docC := identifier.From("docC") // in both Paris and Berlin.

	parisPath := loc.String() + ":" + eu.String() + "/" + paris.String()
	berlinPath := loc.String() + ":" + eu.String() + "/" + berlin.String()
	euPath := loc.String() + ":" + eu.String()

	parisLeaf := hierRef(loc, paris, parisPath, "Europe\x00Paris", true)
	berlinLeaf := hierRef(loc, berlin, berlinPath, "Europe\x00Berlin", true)
	euAncestor := hierRef(loc, eu, euPath, "Europe", false)

	indexDocument(t, ctx, esClient, index, hierDoc(docA, []internalSearch.RelClaim{parisLeaf, euAncestor}))
	indexDocument(t, ctx, esClient, index, hierDoc(docB, []internalSearch.RelClaim{berlinLeaf, euAncestor}))
	indexDocument(t, ctx, esClient, index, hierDoc(docC, []internalSearch.RelClaim{parisLeaf, berlinLeaf, euAncestor}))
	refreshIndex(t, ctx, esClient, index)

	// Group by location (a ref column). View resolves to "feed", which enables grouping.
	session := createSession(t, ctx, search.SessionData{ //nolint:exhaustruct_v5
		Sort: []search.SortKey{{Type: "ref", Prop: []string{loc.String()}, Group: true}}, //nolint:exhaustruct_v5
	})

	results, metadata, errE := search.ResultsGet(ctx, getSearchService, &session.SessionData, []string{"en"}, 0)
	require.NoError(t, errE, "% -+#.1v", errE)

	// total counts matching documents (not group placements): docA, docB, docC.
	assert.Equal(t, int64(3), metadata["total"])

	// One top-level group: Europe, with the two cities nested under it, ordered by display label (Berlin, Paris).
	require.Len(t, results, 1)
	assert.Equal(t, eu.String(), results[0].ID)
	require.Len(t, results[0].Group, 2)

	berlinGroup := results[0].Group[0]
	parisGroup := results[0].Group[1]
	assert.Equal(t, berlin.String(), berlinGroup.ID)
	assert.Equal(t, paris.String(), parisGroup.ID)

	// Each city group counts its documents; docC is multi-placed under both cities.
	require.NotNil(t, berlinGroup.Count)
	assert.Equal(t, int64(2), *berlinGroup.Count)
	assert.ElementsMatch(t, []string{docB.String(), docC.String()}, leafIDs(berlinGroup.Group))

	require.NotNil(t, parisGroup.Count)
	assert.Equal(t, int64(2), *parisGroup.Count)
	assert.ElementsMatch(t, []string{docA.String(), docC.String()}, leafIDs(parisGroup.Group))
}

func TestResultsGetGroupedFlatMissing(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	esClient, getSearchService, index := initES(t)

	medium := identifier.From("mediumProp")
	other := identifier.From("otherProp")
	poster := identifier.From("poster")
	book := identifier.From("book")
	otherVal := identifier.From("otherVal")
	docA := identifier.From("docFlatA") // medium: poster.
	docB := identifier.From("docFlatB") // medium: book.
	docC := identifier.From("docFlatC") // medium: both poster and book.
	docD := identifier.From("docFlatD") // no medium.
	docE := identifier.From("docFlatE") // medium: unknown.
	docF := identifier.From("docFlatF") // medium stated as an amount.

	posterRef := flatRef(medium, poster, "Poster")
	bookRef := flatRef(medium, book, "Book")

	one := 1.0
	two := 2.0

	indexDocument(t, ctx, esClient, index, hierDoc(docA, []internalSearch.RelClaim{posterRef}))
	indexDocument(t, ctx, esClient, index, hierDoc(docB, []internalSearch.RelClaim{bookRef}))
	indexDocument(t, ctx, esClient, index, hierDoc(docC, []internalSearch.RelClaim{posterRef, bookRef}))
	indexDocument(t, ctx, esClient, index, hierDoc(docD, []internalSearch.RelClaim{flatRef(other, otherVal, "Other")}))
	// An unknown record and an amount claim for the property both block the missing group (the
	// missing definition excludes any rel, amount, or time claim for the property), while neither
	// contributes a present leaf value, so these documents appear in no group.
	indexDocument(t, ctx, esClient, index, hierDoc(docE, []internalSearch.RelClaim{simpleRelRecord(internalSearch.ClaimTypeUnknown, medium, nil)}))
	indexDocument(t, ctx, esClient, index, idClaimsDoc(docF, internalSearch.ClaimTypes{ //nolint:exhaustruct_v5
		Amount: internalSearch.AmountClaims{amountRecord(medium, nil, &one, &two, nil)},
	}))
	refreshIndex(t, ctx, esClient, index)

	// Group by a flat ref column (medium). View resolves to "feed", which enables grouping.
	session := createSession(t, ctx, search.SessionData{ //nolint:exhaustruct_v5
		Sort: []search.SortKey{{Type: "ref", Prop: []string{medium.String()}, Group: true}}, //nolint:exhaustruct_v5
	})

	results, metadata, errE := search.ResultsGet(ctx, getSearchService, &session.SessionData, []string{"en"}, 0)
	require.NoError(t, errE, "% -+#.1v", errE)

	// total counts matching documents (not group placements): all six documents.
	assert.Equal(t, int64(6), metadata["total"])

	// Two flat single-level groups ordered by display label (Book, Poster), then the missing group last.
	require.Len(t, results, 3)
	bookGroup := results[0]
	posterGroup := results[1]
	missingGroup := results[2]

	assert.Equal(t, book.String(), bookGroup.ID)
	require.NotNil(t, bookGroup.Count)
	assert.Equal(t, int64(2), *bookGroup.Count)
	assert.ElementsMatch(t, []string{docB.String(), docC.String()}, leafIDs(bookGroup.Group))

	assert.Equal(t, poster.String(), posterGroup.ID)
	require.NotNil(t, posterGroup.Count)
	assert.Equal(t, int64(2), *posterGroup.Count)
	assert.ElementsMatch(t, []string{docA.String(), docC.String()}, leafIDs(posterGroup.Group))

	// docD states nothing facetable for medium, so it lands in the trailing synthetic "missing"
	// group. docE and docF state something facetable (an unknown record, an amount claim), so they
	// are not missing, and having no leaf ref value they appear in no group.
	assert.Equal(t, search.MissingValueID, missingGroup.ID)
	require.NotNil(t, missingGroup.Count)
	assert.Equal(t, int64(1), *missingGroup.Count)
	assert.ElementsMatch(t, []string{docD.String()}, leafIDs(missingGroup.Group))
}

func TestResultsGetGroupedMultiLevelMissing(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	esClient, getSearchService, index := initES(t)

	medium := identifier.From("mediumProp2")
	creator := identifier.From("creatorProp2")
	poster := identifier.From("poster2")
	alice := identifier.From("alice2")
	bob := identifier.From("bob2")
	doc1 := identifier.From("docML1") // medium: poster, creator: Alice.
	doc2 := identifier.From("docML2") // medium: poster, creator: Bob.
	doc3 := identifier.From("docML3") // medium: poster, no creator.
	doc4 := identifier.From("docML4") // no medium, creator: Alice.

	posterRef := flatRef(medium, poster, "Poster")
	aliceRef := flatRef(creator, alice, "Alice")
	bobRef := flatRef(creator, bob, "Bob")

	indexDocument(t, ctx, esClient, index, hierDoc(doc1, []internalSearch.RelClaim{posterRef, aliceRef}))
	indexDocument(t, ctx, esClient, index, hierDoc(doc2, []internalSearch.RelClaim{posterRef, bobRef}))
	indexDocument(t, ctx, esClient, index, hierDoc(doc3, []internalSearch.RelClaim{posterRef}))
	indexDocument(t, ctx, esClient, index, hierDoc(doc4, []internalSearch.RelClaim{aliceRef}))
	refreshIndex(t, ctx, esClient, index)

	// Group by medium, then by creator: two leading group columns.
	session := createSession(t, ctx, search.SessionData{ //nolint:exhaustruct_v5
		Sort: []search.SortKey{
			{Type: "ref", Prop: []string{medium.String()}, Group: true},  //nolint:exhaustruct_v5
			{Type: "ref", Prop: []string{creator.String()}, Group: true}, //nolint:exhaustruct_v5
		},
	})

	results, metadata, errE := search.ResultsGet(ctx, getSearchService, &session.SessionData, []string{"en"}, 0)
	require.NoError(t, errE, "% -+#.1v", errE)

	assert.Equal(t, int64(4), metadata["total"])

	// Top level: the poster group, then the missing-medium group last.
	require.Len(t, results, 2)
	posterGroup := results[0]
	missingMedium := results[1]

	assert.Equal(t, poster.String(), posterGroup.ID)
	require.NotNil(t, posterGroup.Count)
	assert.Equal(t, int64(3), *posterGroup.Count)
	assert.Equal(t, 0, posterGroup.Col)

	// Within poster, by creator: Alice, Bob, then the missing-creator group last. Their headings carry the
	// second column's index.
	require.Len(t, posterGroup.Group, 3)
	aliceSub := posterGroup.Group[0]
	bobSub := posterGroup.Group[1]
	missingCreator := posterGroup.Group[2]

	assert.Equal(t, alice.String(), aliceSub.ID)
	assert.Equal(t, 1, aliceSub.Col)
	assert.ElementsMatch(t, []string{doc1.String()}, leafIDs(aliceSub.Group))
	assert.Equal(t, bob.String(), bobSub.ID)
	assert.Equal(t, 1, bobSub.Col)
	assert.ElementsMatch(t, []string{doc2.String()}, leafIDs(bobSub.Group))
	assert.Equal(t, search.MissingValueID, missingCreator.ID)
	assert.Equal(t, 1, missingCreator.Col)
	require.NotNil(t, missingCreator.Count)
	assert.Equal(t, int64(1), *missingCreator.Count)
	assert.ElementsMatch(t, []string{doc3.String()}, leafIDs(missingCreator.Group))

	// The missing-medium group is itself grouped by creator (doc4 under Alice).
	assert.Equal(t, search.MissingValueID, missingMedium.ID)
	assert.Equal(t, 0, missingMedium.Col)
	require.NotNil(t, missingMedium.Count)
	assert.Equal(t, int64(1), *missingMedium.Count)
	require.Len(t, missingMedium.Group, 1)
	assert.Equal(t, alice.String(), missingMedium.Group[0].ID)
	assert.Equal(t, 1, missingMedium.Group[0].Col)
	assert.ElementsMatch(t, []string{doc4.String()}, leafIDs(missingMedium.Group[0].Group))
}

func TestResultsGetGroupedSortTieBreakByIDIntegration(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	esClient, getSearchService, index := initES(t)

	medium := identifier.From("tieMediumProp")
	poster := identifier.From("tiePoster")
	posterRef := flatRef(medium, poster, "Poster")

	// Every document lands in the same group and carries no time, no display-sort label, and no text, so
	// within the group the three keys of the default sort tail ahead of the id all tie. The within-group
	// order is the same buildSort output as the flat path, threaded into the leaf top_hits aggregation, so
	// the id key has to order them there too.
	names := []string{"tieGroup1", "tieGroup2", "tieGroup3", "tieGroup4", "tieGroup5"}
	nameByID := make(map[string]string, len(names))
	expectedIDs := make([]string, 0, len(names))
	for _, name := range names {
		id := identifier.From(name).String()
		nameByID[id] = name
		expectedIDs = append(expectedIDs, id)
	}
	slices.Sort(expectedIDs)

	// Index in descending id order so the index's internal document order is the reverse of the expected one.
	for _, id := range slices.Backward(expectedIDs) {
		indexDocument(t, ctx, esClient, index, hierDoc(identifier.From(nameByID[id]), []internalSearch.RelClaim{posterRef}))
	}
	refreshIndex(t, ctx, esClient, index)

	session := createSession(t, ctx, search.SessionData{ //nolint:exhaustruct_v5
		Sort: []search.SortKey{{Type: "ref", Prop: []string{medium.String()}, Group: true}}, //nolint:exhaustruct_v5
	})

	results, _, errE := search.ResultsGet(ctx, getSearchService, &session.SessionData, []string{"en"}, 0)
	require.NoError(t, errE, "% -+#.1v", errE)

	require.Len(t, results, 1)
	assert.Equal(t, poster.String(), results[0].ID)
	assert.Equal(t, expectedIDs, leafIDs(results[0].Group))
}
