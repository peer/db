package search

import (
	"slices"
	"strings"

	"github.com/elastic/go-elasticsearch/v9/typedapi/esdsl"
	"github.com/elastic/go-elasticsearch/v9/typedapi/types"
	"github.com/elastic/go-elasticsearch/v9/typedapi/types/enums/sortorder"
	"gitlab.com/tozd/go/errors"

	internalSearch "gitlab.com/peerdb/peerdb/internal/search"
)

// groupTopK is the maximum number of documents collected per leaf group by its top_hits aggregation. It
// equals MaxResultsCount because the whole grouped response is capped at MaxResultsCount results (see
// limitGroups) and those results may all fall within a single group, so a smaller per-group cap could drop
// documents that belong within the first MaxResultsCount. A leaf group with more members keeps its first
// groupTopK by the within-group sort.
const groupTopK = MaxResultsCount

// ElasticSearch caps a top_hits aggregation's size at the index's max_inner_result_window, which the mapping
// sets to internalSearch.MaxInnerResultWindow. groupTopK must not exceed it; this assertion fails the build
// otherwise (the runtime symptom would be an ElasticSearch "result window is too large" error).
const _ = uint(internalSearch.MaxInnerResultWindow - groupTopK)

// groupAggName is the top-level aggregation key under which the grouping aggregation is added.
const groupAggName = "group"

// buildGroupAggregation builds the document-level grouping aggregation for the given leading group
// columns. It is wrapped in a match_all filter so the aggregation under groupAggName is a single
// document-level container: inside, "g" is the present branch (documents grouped by their leaf values of
// the first column) and "m" the missing branch (documents that have no claim for the first column). Each
// branch recurses into the next column or, at the last column, collects the documents with top_hits
// ordered by withinSort. isLeaf restricts the present buckets to each document's most-specific values, so
// a document is grouped under its leaf value(s) only; documents with several values appear in several
// groups. A document missing a column's value falls into that column's missing group instead.
func buildGroupAggregation(groupCols []SortKey, withinSort []types.SortCombinationsVariant, lang string) types.AggregationsVariant { //nolint:ireturn
	top := esdsl.NewAggregations().Filter(esdsl.NewMatchAllQuery())
	for _, b := range levelBranches(groupCols, 0, withinSort, lang) {
		top = top.AddAggregation(b.Key, b.Agg)
	}
	return top
}

// namedAgg is one keyed sub-aggregation to attach to a document-level aggregations container.
type namedAgg struct {
	Key string
	Agg types.AggregationsVariant
}

// levelBranches returns the sub-aggregations to attach at a document-level point for the group columns
// from idx onward: the present ("g") and missing ("m") branches for column idx, or, once idx is past the
// last column, the leaf "hits" that collects the documents reaching this point.
func levelBranches(cols []SortKey, idx int, withinSort []types.SortCombinationsVariant, lang string) []namedAgg {
	if idx >= len(cols) {
		topHits := esdsl.NewTopHitsAggregation().Size(groupTopK).Source_(esdsl.NewSourceConfig().Bool(false))
		if len(withinSort) > 0 {
			topHits = topHits.Sort(withinSort...)
		}
		return []namedAgg{{Key: "hits", Agg: esdsl.NewAggregations().TopHits(topHits)}}
	}
	return []namedAgg{
		{Key: "g", Agg: presentBranch(cols, idx, withinSort, lang)},
		{Key: "m", Agg: missingBranch(cols, idx, withinSort, lang)},
	}
}

// presentBranch groups the documents reaching this point by their leaf values of cols[idx]:
// nested(claims.rel) -> filter(prop & isLeaf) -> terms(toPath) -> { display path, reverse_nested -> next
// column or hits }. The reverse_nested "back" returns to the document level, where the next column's
// branches (or the leaf hits) are attached. withinSort orders the documents inside each leaf group.
// The isLeaf term matches only ref records (the other claim types never carry isLeaf true), so no
// claimType term is needed.
func presentBranch(cols []SortKey, idx int, withinSort []types.SortCombinationsVariant, lang string) types.AggregationsVariant { //nolint:ireturn
	prop := cols[idx].Prop[0]

	// The reverse_nested "back" returns to the document level: the next group level, or the leaf documents.
	back := esdsl.NewAggregations().ReverseNested(esdsl.NewReverseNestedAggregation())
	for _, b := range levelBranches(cols, idx+1, withinSort, lang) {
		back = back.AddAggregation(b.Key, b.Agg)
	}

	// The bucket key is the value's toPathSortKey (folded display path, then the hex-encoded id path). Ordering
	// by _key ascending truncates to the alphabetically-first MaxResultsCount values exactly (term ordering
	// is exact across shards, unlike _count), and the hex id half keeps distinct values that share a display
	// label in separate buckets. parsePresent splits the key back into the id chain and display labels.
	buckets := esdsl.NewAggregations().
		Terms(esdsl.NewTermsAggregation().Field(relPath+".toPathSortKey."+lang).Size(MaxResultsCount).
			Order(esdsl.NewAggregateOrder().Map(map[string]sortorder.SortOrder{"_key": sortorder.Asc}))).
		AddAggregation("back", back)

	filterQuery := esdsl.NewBoolQuery().Must(
		esdsl.NewTermQuery(relPath+".prop", esdsl.NewFieldValue().String(prop)),
		esdsl.NewTermQuery(relPath+".isLeaf", esdsl.NewFieldValue().Bool(true)),
	)

	return esdsl.NewAggregations().
		Nested(esdsl.NewNestedAggregation().Path(relPath)).
		AddAggregation("f", esdsl.NewAggregations().Filter(filterQuery).AddAggregation("b", buckets))
}

// missingBranch holds the documents reaching this point that state nothing facetable for cols[idx]:
// a filter that excludes every document with any rel, amount, or time record under the property,
// then the next column's branches (or the leaf hits). It mirrors the missing definition the facet
// filters use, so the missing group matches the facet's missing bucket. isLeaf is not part of the
// exclusion: a document with any value for the property has at least one leaf record, so excluding by
// property alone keeps present and missing disjoint and jointly exhaustive.
func missingBranch(cols []SortKey, idx int, withinSort []types.SortCombinationsVariant, lang string) types.AggregationsVariant { //nolint:ireturn
	prop := cols[idx].Prop[0]

	missing := esdsl.NewAggregations().Filter(esdsl.NewBoolQuery().MustNot(
		esdsl.NewNestedQuery(esdsl.NewTermQuery(relPath+".prop", esdsl.NewFieldValue().String(prop))).Path(relPath),
		esdsl.NewNestedQuery(esdsl.NewTermQuery(amountPath+".prop", esdsl.NewFieldValue().String(prop))).Path(amountPath),
		esdsl.NewNestedQuery(esdsl.NewTermQuery(timePath+".prop", esdsl.NewFieldValue().String(prop))).Path(timePath),
	))
	for _, b := range levelBranches(cols, idx+1, withinSort, lang) {
		missing = missing.AddAggregation(b.Key, b.Agg)
	}
	return missing
}

// bucketEntry is one leaf-value bucket of a group level: IDs is the value's hierarchy id path (root to
// leaf), Labels the matching display labels, Count the number of documents at this value, and Direct the
// already-folded content attached at this value (the next column's groups, or the documents).
type bucketEntry struct {
	IDs    []string
	Labels []string
	Count  int64
	Direct []Result
}

// leadingGroupKeys returns the leading contiguous run of group=true sort keys, which define the group
// levels. validateSort guarantees group keys cannot follow a non-group key.
func leadingGroupKeys(sort []SortKey) []SortKey {
	n := 0
	for n < len(sort) && sort[n].Group {
		n++
	}
	return sort[:n]
}

// foldGroups parses the grouping aggregation from the response and folds it into a nested Result tree.
func foldGroups(aggs map[string]types.Aggregate, groupCols []SortKey) ([]Result, errors.E) {
	top, errE := internalSearch.AggAs[types.FilterAggregate](aggs, groupAggName)
	if errE != nil {
		return nil, errE
	}
	return foldDocLevel(top.Aggregations, groupCols, 0)
}

// limitGroups keeps only the first limit leaf (document) results of a grouped tree in traversal order and
// returns the kept tree together with the number of leaf results it holds. Group headings do not count
// toward the limit, and a multi-valued document appearing under several groups counts once per appearance.
// A group all of whose results fall past the limit is dropped, so no empty heading is emitted. This applies
// in Go the cap the flat path gets from Size(MaxResultsCount); Elasticsearch cannot apply it across the
// grouping buckets because the limit spans groups. A kept heading's Count is left untouched: it reports the
// true number of documents in the group, even when not all of them are sent.
func limitGroups(results []Result, limit int) ([]Result, int) {
	out := make([]Result, 0, len(results))
	used := 0
	for i := range results {
		if used >= limit {
			break
		}
		r := results[i]
		if r.Group == nil {
			out = append(out, r)
			used++
			continue
		}
		kept, n := limitGroups(r.Group, limit-used)
		if n == 0 {
			continue
		}
		r.Group = kept
		out = append(out, r)
		used += n
	}
	return out, used
}

// foldDocLevel folds the document-level aggregations at group level idx into ordered results: the present
// groups (ordered by display label), then a trailing "missing" group for documents missing a value at
// this level. Once idx is past the last column it returns the level's documents as plain (leaf) results.
func foldDocLevel(docAggs map[string]types.Aggregate, cols []SortKey, idx int) ([]Result, errors.E) {
	if idx >= len(cols) {
		return foldHits(docAggs)
	}

	entries, errE := parsePresent(docAggs, cols, idx)
	if errE != nil {
		return nil, errE
	}
	results := foldLevel(entries, cols[idx].Descending, idx)

	// The missing group always sorts after the present groups, regardless of sort direction (mirroring
	// the missing-last convention of buildSort), and is omitted when no document is missing the value. It
	// is identified by the MissingValueID sentinel ID, the same one the reference filter's missing bucket uses.
	missing, errE := internalSearch.AggAs[types.FilterAggregate](docAggs, "m")
	if errE != nil {
		return nil, errE
	}
	if missing.DocCount > 0 {
		direct, errE := foldDocLevel(missing.Aggregations, cols, idx+1)
		if errE != nil {
			return nil, errE
		}
		count := missing.DocCount
		results = append(results, Result{ID: MissingValueID, Count: &count, Col: idx, Group: direct})
	}
	return results, nil
}

// parsePresent reads the present branch ("g") at group level idx (nested(claims.rel) -> filter -> terms),
// recursively folding each leaf-value bucket's documents through the deeper levels. The display path needs
// no language here: the per-language toDisplayPath field was already selected when the aggregation was built.
func parsePresent(docAggs map[string]types.Aggregate, cols []SortKey, idx int) ([]bucketEntry, errors.E) {
	nested, errE := internalSearch.AggAs[types.NestedAggregate](docAggs, "g")
	if errE != nil {
		return nil, errE
	}
	filtered, errE := internalSearch.AggAs[types.FilterAggregate](nested.Aggregations, "f")
	if errE != nil {
		return nil, errE
	}
	terms, errE := internalSearch.AggAs[types.StringTermsAggregate](filtered.Aggregations, "b")
	if errE != nil {
		return nil, errE
	}
	buckets, ok := terms.Buckets.([]types.StringTermsBucket)
	if !ok {
		errE := errors.New("unexpected bucket type for group level")
		errors.Details(errE)["sort"] = idx
		return nil, errE
	}

	entries := make([]bucketEntry, 0, len(buckets))
	for i := range buckets {
		bucket := buckets[i]
		key, ok := bucket.Key.(string)
		if !ok {
			continue
		}
		ids, labels := parseSortKey(key)
		if len(ids) == 0 {
			continue
		}

		back, errE := internalSearch.AggAs[types.ReverseNestedAggregate](bucket.Aggregations, "back")
		if errE != nil {
			return nil, errE
		}

		direct, errE := foldDocLevel(back.Aggregations, cols, idx+1)
		if errE != nil {
			return nil, errE
		}

		entries = append(entries, bucketEntry{
			IDs:    ids,
			Labels: labels,
			Count:  back.DocCount,
			Direct: direct,
		})
	}
	return entries, nil
}

// foldHits reads the leaf-group documents from the top_hits aggregation as plain (leaf) results.
func foldHits(aggs map[string]types.Aggregate) ([]Result, errors.E) {
	hits, errE := internalSearch.AggAs[types.TopHitsAggregate](aggs, "hits")
	if errE != nil {
		return nil, errE
	}
	out := make([]Result, 0, len(hits.Hits.Hits))
	for _, hit := range hits.Hits.Hits {
		if hit.Id_ != nil {
			out = append(out, Result{ID: *hit.Id_}) //nolint:exhaustruct_v5
		}
	}
	return out, nil
}

// groupNode is a node in the per-column hierarchy trie used to fold leaf-value buckets into nested groups.
type groupNode struct {
	ID    string
	Label string
	// Count is set when this node is itself a stated leaf value (a bucket); nil for synthesized ancestors.
	Count *int64
	// Direct is the content attached directly at this value (deeper-column groups, or documents).
	Direct   []Result
	Children map[string]*groupNode
	Order    []string
}

func newGroupNode(id string) *groupNode {
	return &groupNode{ID: id, Label: "", Count: nil, Direct: nil, Children: map[string]*groupNode{}, Order: nil}
}

// foldLevel builds the hierarchy trie from one group level's leaf-value buckets and returns the ordered
// nested results. desc reverses the per-level display-label ordering of group headings. col is the group
// column index stamped onto every heading of this level (including synthesized hierarchy ancestors).
func foldLevel(entries []bucketEntry, desc bool, col int) []Result {
	root := newGroupNode("")
	for _, e := range entries {
		node := root
		for i, id := range e.IDs {
			child, ok := node.Children[id]
			if !ok {
				child = newGroupNode(id)
				node.Children[id] = child
				node.Order = append(node.Order, id)
			}
			if child.Label == "" && i < len(e.Labels) {
				child.Label = e.Labels[i]
			}
			node = child
		}
		count := e.Count
		node.Count = &count
		node.Direct = append(node.Direct, e.Direct...)
	}
	return root.Results(desc, col)
}

// Results returns this node's children as ordered group headings followed by this node's own direct
// content. Children are ordered by display label (ascending, or descending when desc).
func (n *groupNode) Results(desc bool, col int) []Result {
	order := slices.Clone(n.Order)
	slices.SortStableFunc(order, func(a, b string) int {
		c := strings.Compare(n.Children[a].Label, n.Children[b].Label)
		if desc {
			return -c
		}
		return c
	})
	out := make([]Result, 0, len(order)+len(n.Direct))
	for _, id := range order {
		child := n.Children[id]
		out = append(out, Result{ID: child.ID, Count: child.Count, Col: col, Group: child.Results(desc, col)})
	}
	return append(out, n.Direct...)
}

// parseSortKey splits a toPathSortKey bucket key ("<displayPath>\x01<hex(raw id chain)>") into the value's
// id chain (root to leaf) and the matching display labels. The id half is the chain's raw bytes hex-encoded
// (see internalSearch.DecodeSortKeyPath) so it survives the keyword normalizer; the display half is the
// (folded) per-level labels joined by null bytes. It returns nil ids when the id half is malformed.
func parseSortKey(key string) ([]string, []string) {
	displayPath, encodedIDs, ok := strings.Cut(key, internalSearch.SortKeySeparator)
	if !ok {
		return nil, nil
	}
	return internalSearch.DecodeSortKeyPath(encodedIDs), strings.Split(displayPath, internalSearch.HierarchyPathSeparator)
}
