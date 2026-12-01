// Package document provides data structures and operations for PeerDB documents and their claims.
package document

import (
	"cmp"
	"encoding/json"
	"fmt"
	"iter"
	"math"
	"slices"
	"strings"

	"github.com/mohae/deepcopy"
	"gitlab.com/tozd/go/errors"
	"gitlab.com/tozd/go/x"
	"gitlab.com/tozd/identifier"

	internalCore "gitlab.com/peerdb/peerdb/internal/core"
)

// sortByConfidence sorts claims in decreasing confidence order. The sort is stable, so claims of equal
// confidence stay in the order the document has them in: nothing else says which of them comes first (a
// claim's identifier is assigned and says nothing about what the claim is worth), and the first of them is
// what the best claim of a property is, so the document is what decides it.
func sortByConfidence(claims []Claim) {
	slices.SortStableFunc(claims, func(a, b Claim) int {
		// Reverse order: higher confidence first.
		return cmp.Compare(b.GetConfidence(), a.GetConfidence())
	})
}

// Claim is the interface for all claim types in PeerDB documents.
type Claim interface {
	ClaimsContainer

	GetConfidence() Confidence
	GetProp() Reference
	GetSub() *ClaimTypes
	SetSub(sub *ClaimTypes)
	// EqualityKey returns what the claim says, as a string two claims share exactly when they say
	// the same thing: their type (which a claim's own fields do not carry - in a document it is the
	// claim list a claim is in - and without which a has, a none and an unknown claim would all say
	// the same) and their values. The claim's ID and its sub-claims are part of it only when asked
	// for: two claims saying the same thing are still two claims, so equality leaves the IDs out,
	// while a signature which has to tell them apart asks for them. The sub-claims are keyed the same
	// way (identities and all, as asked) and sorted, so the order they are stored in does not decide
	// the answer. In sync with Claim.EqualityKey in src/document/claims.ts.
	EqualityKey(withID, withSub bool) (string, errors.E)
}

// Claims is the interface for types that hold and manipulate a collection of claims.
type Claims interface {
	Visit(visitor Visitor) errors.E
	Get(propID identifier.Identifier) []Claim
	Remove(propID identifier.Identifier) []Claim
	GetByID(id identifier.Identifier) Claim
	RemoveByID(id identifier.Identifier) Claim
	Add(claim Claim) errors.E
	Size() int
	AllClaims() iter.Seq[Claim]
	Validate() errors.E
}

var (
	_ Claim = (*IdentifierClaim)(nil)
	_ Claim = (*StringClaim)(nil)
	_ Claim = (*HTMLClaim)(nil)
	_ Claim = (*AmountClaim)(nil)
	_ Claim = (*AmountIntervalClaim)(nil)
	_ Claim = (*TimeClaim)(nil)
	_ Claim = (*TimeIntervalClaim)(nil)
	_ Claim = (*LinkClaim)(nil)
	_ Claim = (*ReferenceClaim)(nil)
	_ Claim = (*HasClaim)(nil)
	_ Claim = (*NoneClaim)(nil)
	_ Claim = (*UnknownClaim)(nil)
)

// claimEqualityKey builds the claim's equality key (see Claim.EqualityKey). The claim is marshaled
// with its sub-claims cleared and, unless they are asked for, its ID dropped; the sub-claims (when
// asked for) contribute their own keys, sorted so their order does not decide the answer.
func claimEqualityKey(claim Claim, claimType string, withID, withSub bool) (string, errors.E) {
	copied, ok := deepcopy.Copy(claim).(Claim)
	if !ok {
		return "", errors.New("deep copy returned unexpected type")
	}
	copied.SetSub(nil)
	data, errE := x.MarshalWithoutEscapeHTML(copied)
	if errE != nil {
		return "", errE
	}
	// Dropping the ID from the marshaled fields (instead of zeroing it on the copy) keeps this
	// working for any claim type: the fields are re-marshaled from a map, which orders its keys.
	var fields map[string]json.RawMessage
	errE = x.Unmarshal(data, &fields)
	if errE != nil {
		return "", errE
	}
	if !withID {
		delete(fields, "id")
	}
	own, errE := x.MarshalWithoutEscapeHTML(fields)
	if errE != nil {
		return "", errE
	}
	if !withSub {
		return claimType + ":" + string(own), nil
	}
	sub := claim.GetSub()
	if sub == nil {
		return claimType + ":" + string(own), nil
	}
	keys := []string{}
	for subClaim := range sub.AllClaims() {
		key, errE := subClaim.EqualityKey(withID, true)
		if errE != nil {
			return "", errE
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	// Each sub-claim's key is preceded by the separator, so a claim carrying none says the same thing
	// whether or not they are asked for. Keys still cannot collide: what a claim says is one JSON
	// object, so a key with sub-claims (object, separator, object, ...) never reads as one without.
	var key strings.Builder
	key.WriteString(claimType)
	key.WriteString(":")
	key.Write(own)
	for _, subKey := range keys {
		key.WriteString("|")
		key.WriteString(subKey)
	}
	return key.String(), nil
}

// getClaimsOfType returns all claims of the concrete type T matching the given property ID,
// sorted by decreasing confidence.
//
// It operates like Claims.Get but returns the concrete claim type instead of the Claim interface.
//
// Because Go does not support generic interface methods, this is a top-level function.
func getClaimsOfType[T any, PT interface {
	*T
	Claim
}](claims Claims, propID identifier.Identifier) []PT {
	// Get already returns claims sorted by decreasing confidence.
	all := claims.Get(propID)
	result := make([]PT, 0, len(all))
	for _, c := range all {
		if typed, ok := c.(PT); ok {
			result = append(result, typed)
		}
	}
	return result
}

// GetBestClaimOfType returns the best (one with highest confidence) claim of the concrete type
// T matching the given property ID, or the zero value of T if no matching claim is found.
//
// Claim has to have at least LowConfidence confidence.
//
// Because Go does not support generic interface methods, this is a top-level function.
// TODO: Support also negation claims (i.e., those with negative confidence).
func GetBestClaimOfType[T any, PT interface { //nolint:ireturn
	*T
	Claim
}](claims Claims, propID identifier.Identifier) PT {
	// The best claim is really the first one because GetClaimsOfType returns claims in decreasing confidence.
	for _, c := range GetClaimsOfTypeWithConfidence[T, PT](claims, propID, LowConfidence) {
		return c
	}
	return *new(PT)
}

// getAllClaimsOfType returns all claims of the concrete type T,
// sorted by decreasing confidence.
//
// Because Go does not support generic interface methods, this is a top-level function.
func getAllClaimsOfType[T any, PT interface {
	*T
	Claim
}](claims Claims) []PT {
	var result []PT
	for c := range claims.AllClaims() {
		if typed, ok := c.(PT); ok {
			result = append(result, typed)
		}
	}
	// Stable for the same reason sortByConfidence is: claims of equal confidence stay in the order the
	// document has them in.
	slices.SortStableFunc(result, func(a, b PT) int {
		// Reverse order: higher confidence first.
		return cmp.Compare(b.GetConfidence(), a.GetConfidence())
	})
	return result
}

// GetAllClaimsOfTypeWithConfidence returns all claims of the concrete type T,
// sorted by decreasing confidence, that have confidence equal to or higher than
// the specified minimum confidence.
//
// If confidence is 0, it defaults to LowConfidence.
//
// Because Go does not support generic interface methods, this is a top-level function.
// TODO: Support also negation claims (i.e., those with negative confidence).
func GetAllClaimsOfTypeWithConfidence[T any, PT interface {
	*T
	Claim
}](claims Claims, confidence Confidence) []PT {
	if confidence == 0 {
		confidence = LowConfidence
	}
	all := getAllClaimsOfType[T, PT](claims)
	result := make([]PT, 0, len(all))
	for _, c := range all {
		if c.GetConfidence() >= confidence {
			result = append(result, c)
		} else {
			// Because GetAllClaimsOfType returns claims sorted by decreasing confidence, we can break here.
			break
		}
	}
	return result
}

// GetClaimsOfTypeWithConfidence returns all claims of the concrete type T matching the given
// property ID, sorted by decreasing confidence, that have confidence equal to or higher than
// the specified minimum confidence.
//
// If confidence is 0, it defaults to LowConfidence.
//
// Because Go does not support generic interface methods, this is a top-level function.
// TODO: Support also negation claims (i.e., those with negative confidence).
func GetClaimsOfTypeWithConfidence[T any, PT interface {
	*T
	Claim
}](claims Claims, propID identifier.Identifier, confidence Confidence) []PT {
	if confidence == 0 {
		confidence = LowConfidence
	}
	all := getClaimsOfType[T, PT](claims, propID)
	result := make([]PT, 0, len(all))
	for _, c := range all {
		if c.GetConfidence() >= confidence {
			result = append(result, c)
		} else {
			// Because GetClaimsOfType returns claims sorted by decreasing confidence, we can break here.
			break
		}
	}
	return result
}

// UndeterminedLanguage is the language code used for claims without a specific language.
const UndeterminedLanguage = "und"

// isRecognizedLanguage reports whether code is recognized by languagePriority: a code is
// recognized if it is a key (an enabled language) or appears as a fallback target of some
// key. A fallback-target-only language is recognized so its content can be grouped under
// its own code and serve as a display fallback, even though it is not itself enabled.
func isRecognizedLanguage(code string, languagePriority map[string][]string) bool {
	if _, ok := languagePriority[code]; ok {
		return true
	}
	for _, fallbacks := range languagePriority {
		if slices.Contains(fallbacks, code) {
			return true
		}
	}
	return false
}

// extractClaimLanguages extracts language codes from a claim's IN_LANGUAGE references.
//
// It maps language document IDs to codes using languageCodes, and keeps codes recognized by
// languagePriority (a key or a fallback target).
//
// Returns UndeterminedLanguage if no languages are specified or none can be resolved.
func extractClaimLanguages(claims Claims, languageCodes map[identifier.Identifier]string, languagePriority map[string][]string) []string {
	refs := GetClaimsOfTypeWithConfidence[ReferenceClaim](claims, internalCore.InLanguagePropID, LowConfidence)
	var codes []string
	for _, ref := range refs {
		if code, ok := languageCodes[ref.To.ID]; ok {
			if isRecognizedLanguage(code, languagePriority) {
				codes = append(codes, code)
			}
		}
	}
	if len(codes) == 0 {
		return []string{UndeterminedLanguage}
	}
	return codes
}

// GetClaimsAndLanguageOfTypeWithConfidence returns claims of a given type for the specified
// property IDs, filtered by minimum confidence, sorted by decreasing confidence,
// grouped by language. Languages are extracted from each claim's IN_LANGUAGE sub-claim
// references using languageCodes to map language document IDs to codes. Only languages
// recognized by languagePriority (a key or a fallback target) are kept.
//
// Because Go does not support generic interface methods, this is a top-level function.
func GetClaimsAndLanguageOfTypeWithConfidence[T any, PT interface {
	*T
	Claim
}](
	claims Claims, propIDs []identifier.Identifier, confidence Confidence,
	languageCodes map[identifier.Identifier]string, languagePriority map[string][]string,
) map[string][]PT {
	grouped := map[string][]PT{}
	for _, propID := range propIDs {
		for _, c := range GetClaimsOfTypeWithConfidence[T, PT](claims, propID, confidence) {
			for _, lang := range extractClaimLanguages(c, languageCodes, languagePriority) {
				grouped[lang] = append(grouped[lang], c)
			}
		}
	}
	if len(grouped) == 0 {
		return nil
	}
	for lang, entries := range grouped {
		// Sort by decreasing confidence.
		slices.SortStableFunc(entries, func(a, b PT) int {
			return cmp.Compare(b.GetConfidence(), a.GetConfidence())
		})
		// Store it back.
		grouped[lang] = entries
	}
	return grouped
}

// getFallbackLanguages returns the fallback language chain for a given language.
//
// If the language has an entry in languagePriority, that entry is used.
// Otherwise, the fallback is the undetermined language (unless the language is itself undetermined).
func getFallbackLanguages(lang string, languagePriority map[string][]string) []string {
	if languagePriority != nil {
		if fallbacks, ok := languagePriority[lang]; ok {
			return fallbacks
		}
	}
	// Default: try undetermined language, unless lang is already undetermined.
	if lang != UndeterminedLanguage {
		return []string{UndeterminedLanguage}
	}
	return nil
}

// SelectClaimsByLanguage selects claims of a given type for the specified property IDs,
// filtered by minimum confidence, using the language fallback chain. It returns the
// first set of claims (grouped by language) for which the selector returns true,
// walking the language chain in order. Returns nil if no language produces a match.
//
// Because Go does not support generic interface methods, this is a top-level function.
func SelectClaimsByLanguage[T any, PT interface {
	*T
	Claim
}](
	claims Claims,
	propIDs []identifier.Identifier,
	language string,
	selector func(claims []PT) bool,
	confidence Confidence,
	languageCodes map[identifier.Identifier]string,
	languagePriority map[string][]string,
) []PT {
	claimsByLanguage := GetClaimsAndLanguageOfTypeWithConfidence[T, PT](claims, propIDs, confidence, languageCodes, languagePriority)
	chain := append([]string{language}, getFallbackLanguages(language, languagePriority)...)
	for _, tryLang := range chain {
		langClaims := claimsByLanguage[tryLang]
		if langClaims == nil {
			continue
		}
		if selector(langClaims) {
			return langClaims
		}
	}
	return nil
}

// ClaimOrderInList is where a claim states it belongs among the claims it is listed with, read from its
// ORDER_IN_LIST sub-claim. A claim which states no order, or states one which is not a number, is placed
// after every claim which states one, so that a claim nobody has placed never comes ahead of the placed
// ones. An order of zero is an order like any other and is kept as one.
func ClaimOrderInList(claims Claims) float64 {
	orderClaim := GetBestClaimOfType[AmountClaim](claims, internalCore.OrderInListPropID)
	if orderClaim == nil {
		return math.MaxFloat64
	}
	order, errE := orderClaim.Amount.Float64(0)
	if errE != nil {
		return math.MaxFloat64
	}
	return order
}

// GetClaimsListsOfType groups claims of the concrete type T matching the given property ID
// by their LIST sub-claim and sorts within each list by the ORDER_IN_LIST sub-claim.
// Returns a slice of lists, where each list is a slice of claims sorted by order.
//
// A claim which states no order is placed after every claim which states one, and claims which
// share an order (those without one among them) keep the order they are in on the document. The
// lists come back in the order their first claim is in on the document. Neither the claims nor the
// lists are ordered by anything of their own (their identifiers are assigned and say nothing about
// where a claim belongs), so what the document says is what decides, and the same document is
// always answered the same way.
//
// Claim has to have at least LowConfidence confidence.
//
// Because Go does not support generic interface methods, this is a top-level function.
// TODO: Support also negation claims (i.e., those with negative confidence).
// TODO: Handle sub-lists. Children lists should be nested and not just added as additional lists to the list of lists.
// TODO: Sort lists between themselves by (average) confidence?
func GetClaimsListsOfType[T any, PT interface {
	*T
	Claim
}](claims Claims, propID identifier.Identifier) [][]PT {
	all := GetClaimsOfTypeWithConfidence[T, PT](claims, propID, LowConfidence)
	if len(all) == 0 {
		return nil
	}

	type entry struct {
		claim PT
		order float64
	}

	claimsPerList := map[string][]entry{}
	// The lists in the order their first claim was seen in, so that ranging over the map does not decide it.
	listIDs := []string{}
	for _, c := range all {
		listID := "none"
		if listClaim := GetBestClaimOfType[IdentifierClaim](Claim(c), internalCore.ListPropID); listClaim != nil {
			listID = listClaim.Value
		}
		order := ClaimOrderInList(Claim(c))
		if _, ok := claimsPerList[listID]; !ok {
			listIDs = append(listIDs, listID)
		}
		claimsPerList[listID] = append(claimsPerList[listID], entry{claim: c, order: order})
	}

	result := make([][]PT, 0, len(claimsPerList))
	for _, listID := range listIDs {
		entries := claimsPerList[listID]
		// The sort is stable so that claims which share an order stay in the order the document has them in.
		slices.SortStableFunc(entries, func(a, b entry) int {
			return cmp.Compare(a.order, b.order)
		})
		list := make([]PT, 0, len(entries))
		for _, e := range entries {
			list = append(list, e.claim)
		}
		result = append(result, list)
	}
	return result
}

// ClaimTypes organizes claims by their type.
type ClaimTypes struct {
	Identifier     IdentifierClaims     `json:"id,omitempty"`             //exhaustruct:optional
	String         StringClaims         `json:"string,omitempty"`         //exhaustruct:optional
	HTML           HTMLClaims           `json:"html,omitempty"`           //exhaustruct:optional
	Amount         AmountClaims         `json:"amount,omitempty"`         //exhaustruct:optional
	AmountInterval AmountIntervalClaims `json:"amountInterval,omitempty"` //exhaustruct:optional
	Time           TimeClaims           `json:"time,omitempty"`           //exhaustruct:optional
	TimeInterval   TimeIntervalClaims   `json:"timeInterval,omitempty"`   //exhaustruct:optional
	Link           LinkClaims           `json:"link,omitempty"`           //exhaustruct:optional
	Reference      ReferenceClaims      `json:"ref,omitempty"`            //exhaustruct:optional
	Has            HasClaims            `json:"has,omitempty"`            //exhaustruct:optional
	None           NoneClaims           `json:"none,omitempty"`           //exhaustruct:optional
	Unknown        UnknownClaims        `json:"unknown,omitempty"`        //exhaustruct:optional
}

var _ Claims = (*ClaimTypes)(nil)

// Add adds a claim to the appropriate typed slice based on the claim's type.
func (c *ClaimTypes) Add(claim Claim) errors.E {
	if claim == nil {
		errE := errors.New("claim type not supported")
		errors.Details(errE)["type"] = fmt.Sprintf("%T", claim)
		return errE
	}

	claimID := claim.GetID()
	if c.GetByID(claimID) != nil {
		errE := errors.New("claim with ID already exists")
		errors.Details(errE)["id"] = claimID
		return errE
	}

	switch cl := claim.(type) {
	case *IdentifierClaim:
		c.Identifier = append(c.Identifier, *cl)
	case *StringClaim:
		c.String = append(c.String, *cl)
	case *HTMLClaim:
		c.HTML = append(c.HTML, *cl)
	case *AmountClaim:
		c.Amount = append(c.Amount, *cl)
	case *AmountIntervalClaim:
		c.AmountInterval = append(c.AmountInterval, *cl)
	case *TimeClaim:
		c.Time = append(c.Time, *cl)
	case *TimeIntervalClaim:
		c.TimeInterval = append(c.TimeInterval, *cl)
	case *LinkClaim:
		c.Link = append(c.Link, *cl)
	case *ReferenceClaim:
		c.Reference = append(c.Reference, *cl)
	case *HasClaim:
		c.Has = append(c.Has, *cl)
	case *NoneClaim:
		c.None = append(c.None, *cl)
	case *UnknownClaim:
		c.Unknown = append(c.Unknown, *cl)
	default:
		errE := errors.New("claim type not supported")
		errors.Details(errE)["type"] = fmt.Sprintf("%T", claim)
		return errE
	}

	return nil
}

// Get returns all claims with the given property ID, sorted by decreasing confidence.
func (c *ClaimTypes) Get(propID identifier.Identifier) []Claim {
	v := GetByPropIDVisitor{
		ID:     propID,
		Action: Keep,
		Result: []Claim{},
	}
	_ = c.Visit(&v)
	sortByConfidence(v.Result)
	return v.Result
}

// GetByID returns the claim with the given ID.
func (c *ClaimTypes) GetByID(id identifier.Identifier) Claim { //nolint:ireturn
	v := GetByIDVisitor{
		ID:     id,
		Action: KeepAndStop,
		Result: nil,
	}
	_ = c.Visit(&v)
	return v.Result
}

// Remove removes and returns all claims with the given property ID.
func (c *ClaimTypes) Remove(propID identifier.Identifier) []Claim {
	v := GetByPropIDVisitor{
		ID:     propID,
		Action: Drop,
		Result: []Claim{},
	}
	_ = c.Visit(&v)
	return v.Result
}

// RemoveByID removes and returns the claim with the given ID.
func (c *ClaimTypes) RemoveByID(id identifier.Identifier) Claim { //nolint:ireturn
	v := GetByIDVisitor{
		ID:     id,
		Action: DropAndStop,
		Result: nil,
	}
	_ = c.Visit(&v)
	return v.Result
}

// findContainer returns the ClaimTypes that directly holds the claim with the given ID
// (this ClaimTypes, or recursively one of its sub-claim collections), or nil if no claim
// with that ID exists.
func (c *ClaimTypes) findContainer(id identifier.Identifier) *ClaimTypes {
	if c == nil {
		return nil
	}
	for claim := range c.AllClaims() {
		if claim.GetID() == id {
			return c
		}
		if found := claim.GetSub().findContainer(id); found != nil {
			return found
		}
	}
	return nil
}

// ReplaceByID replaces the claim with the given ID with newClaim, in the same collection
// (top-level or nested under a parent) where the original claim was found. Sub-claims are
// not transferred to newClaim; the caller handles any sub-claim preservation. It returns
// the replaced claim, or nil if no claim with the given ID was found.
func (c *ClaimTypes) ReplaceByID(id identifier.Identifier, newClaim Claim) (Claim, errors.E) { //nolint:ireturn
	container := c.findContainer(id)
	if container == nil {
		return nil, nil //nolint:nilnil
	}
	old := container.RemoveByID(id)
	errE := container.Add(newClaim)
	return old, errE
}

// Size returns the total number of claims across all types.
func (c *ClaimTypes) Size() int {
	if c == nil {
		return 0
	}

	s := 0
	s += len(c.Identifier)
	s += len(c.String)
	s += len(c.HTML)
	s += len(c.Amount)
	s += len(c.AmountInterval)
	s += len(c.Time)
	s += len(c.TimeInterval)
	s += len(c.Link)
	s += len(c.Reference)
	s += len(c.Has)
	s += len(c.None)
	s += len(c.Unknown)
	return s
}

// SizeWithSub returns the total number of claims across all types, counting
// recursively into sub-claims.
func (c *ClaimTypes) SizeWithSub() int {
	if c == nil {
		return 0
	}

	s := c.Size()
	for i := range c.Identifier {
		s += c.Identifier[i].Sub.SizeWithSub()
	}
	for i := range c.String {
		s += c.String[i].Sub.SizeWithSub()
	}
	for i := range c.HTML {
		s += c.HTML[i].Sub.SizeWithSub()
	}
	for i := range c.Amount {
		s += c.Amount[i].Sub.SizeWithSub()
	}
	for i := range c.AmountInterval {
		s += c.AmountInterval[i].Sub.SizeWithSub()
	}
	for i := range c.Time {
		s += c.Time[i].Sub.SizeWithSub()
	}
	for i := range c.TimeInterval {
		s += c.TimeInterval[i].Sub.SizeWithSub()
	}
	for i := range c.Link {
		s += c.Link[i].Sub.SizeWithSub()
	}
	for i := range c.Reference {
		s += c.Reference[i].Sub.SizeWithSub()
	}
	for i := range c.Has {
		s += c.Has[i].Sub.SizeWithSub()
	}
	for i := range c.None {
		s += c.None[i].Sub.SizeWithSub()
	}
	for i := range c.Unknown {
		s += c.Unknown[i].Sub.SizeWithSub()
	}
	return s
}

// SizeWithSubWithConfidence returns the total number of claims with confidence equal to or higher than
// the specified minimum confidence, counting recursively into sub-claims, where a claim below the
// minimum is skipped together with its whole subtree.
//
// If confidence is 0, it defaults to LowConfidence.
func (c *ClaimTypes) SizeWithSubWithConfidence(confidence Confidence) int {
	if c == nil {
		return 0
	}
	if confidence == 0 {
		confidence = LowConfidence
	}
	s := 0
	for claim := range c.AllClaims() {
		if claim.GetConfidence() < confidence {
			continue
		}
		s++
		s += claim.GetSub().SizeWithSubWithConfidence(confidence)
	}
	return s
}

// AllClaims returns an iterator over all claims.
func (c *ClaimTypes) AllClaims() iter.Seq[Claim] {
	return func(yield func(Claim) bool) {
		_ = c.Visit(&AllClaimsVisitor{Yield: yield})
	}
}

// AllClaimsWithSub returns an iterator over all claims, including sub-claims.
func (c *ClaimTypes) AllClaimsWithSub() iter.Seq[Claim] {
	return func(yield func(Claim) bool) {
		_ = c.Visit(&AllClaimsWithSubVisitor{Yield: yield, stopped: false})
	}
}

// Validate checks that all claims are valid.
func (c *ClaimTypes) Validate() errors.E {
	claims := map[identifier.Identifier]bool{}
	for claim := range c.AllClaimsWithSub() {
		errE := claim.Validate()
		if errE != nil {
			return errE
		}
		claimID := claim.GetID()
		if claims[claimID] {
			errE := errors.New("duplicate claim ID")
			errors.Details(errE)["id"] = claimID
			return errE
		}
		claims[claimID] = true
	}
	return nil
}

type (
	// IdentifierClaims is a slice of IdentifierClaim.
	IdentifierClaims = []IdentifierClaim
	// StringClaims is a slice of StringClaim.
	StringClaims = []StringClaim
	// HTMLClaims is a slice of HTMLClaim.
	HTMLClaims = []HTMLClaim
	// AmountClaims is a slice of AmountClaim.
	AmountClaims = []AmountClaim
	// AmountIntervalClaims is a slice of AmountIntervalClaim.
	AmountIntervalClaims = []AmountIntervalClaim
	// TimeClaims is a slice of TimeClaim.
	TimeClaims = []TimeClaim
	// TimeIntervalClaims is a slice of TimeIntervalClaim.
	TimeIntervalClaims = []TimeIntervalClaim
	// LinkClaims is a slice of LinkClaim.
	LinkClaims = []LinkClaim
	// ReferenceClaims is a slice of ReferenceClaim.
	ReferenceClaims = []ReferenceClaim
	// HasClaims is a slice of HasClaim.
	HasClaims = []HasClaim
	// NoneClaims is a slice of NoneClaim.
	NoneClaims = []NoneClaim
	// UnknownClaims is a slice of UnknownClaim.
	UnknownClaims = []UnknownClaim
)

// CoreClaim contains fields common to all claim types.
type CoreClaim struct {
	ID         identifier.Identifier `json:"id"`
	Confidence Confidence            `json:"confidence"`
	Sub        *ClaimTypes           `json:"sub,omitempty"` //exhaustruct:optional
}

// GetID returns the claim's identifier.
func (cc *CoreClaim) GetID() identifier.Identifier {
	return cc.ID
}

// GetConfidence returns the claim's confidence score.
func (cc *CoreClaim) GetConfidence() Confidence {
	return cc.Confidence
}

// GetSub returns the claim's sub-claims, or nil if there are none.
func (cc *CoreClaim) GetSub() *ClaimTypes {
	return cc.Sub
}

// SetSub sets the claim's sub-claims.
func (cc *CoreClaim) SetSub(sub *ClaimTypes) {
	cc.Sub = sub
}

// Validate checks that the claim has valid confidence and that sub-claims are valid.
func (cc *CoreClaim) Validate() errors.E {
	errE := validateConfidence(cc.Confidence)
	if errE != nil {
		return errE
	}

	if cc.Sub != nil {
		return cc.Sub.Validate()
	}

	return nil
}

// Visit applies a visitor to the claim's sub-claims.
func (cc *CoreClaim) Visit(visitor Visitor) errors.E {
	if cc.Sub != nil {
		err := cc.Sub.Visit(visitor)
		if err != nil {
			return err
		}
		// If sub-claims became empty after visiting, we set them to nil.
		if cc.Sub.Size() == 0 {
			cc.Sub = nil
		}
	}
	return nil
}

// Get returns all sub-claims with the given property ID, sorted by decreasing confidence.
func (cc *CoreClaim) Get(propID identifier.Identifier) []Claim {
	v := GetByPropIDVisitor{
		ID:     propID,
		Action: Keep,
		Result: []Claim{},
	}
	_ = cc.Visit(&v)
	sortByConfidence(v.Result)
	return v.Result
}

// Remove removes and returns all sub-claims with the given property ID.
func (cc *CoreClaim) Remove(propID identifier.Identifier) []Claim {
	v := GetByPropIDVisitor{
		ID:     propID,
		Action: Drop,
		Result: []Claim{},
	}
	_ = cc.Visit(&v)
	return v.Result
}

// GetByID returns the sub-claim with the given ID.
func (cc *CoreClaim) GetByID(id identifier.Identifier) Claim { //nolint:ireturn
	v := GetByIDVisitor{
		ID:     id,
		Action: KeepAndStop,
		Result: nil,
	}
	_ = cc.Visit(&v)
	return v.Result
}

// RemoveByID removes and returns the sub-claim with the given ID.
func (cc *CoreClaim) RemoveByID(id identifier.Identifier) Claim { //nolint:ireturn
	v := GetByIDVisitor{
		ID:     id,
		Action: DropAndStop,
		Result: nil,
	}
	_ = cc.Visit(&v)
	return v.Result
}

// Add adds a sub-claim to the claim.
func (cc *CoreClaim) Add(claim Claim) errors.E {
	claimID := claim.GetID()
	if cc.ID == claimID || cc.GetByID(claimID) != nil {
		errE := errors.New("claim with ID already exists")
		errors.Details(errE)["id"] = claimID
		return errE
	}
	if cc.Sub == nil {
		cc.Sub = new(ClaimTypes)
	}
	return cc.Sub.Add(claim)
}

// Size returns the number of sub-claims in the claim.
func (cc *CoreClaim) Size() int {
	return cc.Sub.Size()
}

// AllClaims returns an iterator over all sub-claims.
func (cc *CoreClaim) AllClaims() iter.Seq[Claim] {
	return cc.Sub.AllClaims()
}

// Reference represents a reference to another document.
type Reference struct {
	ID identifier.Identifier `json:"id"`
}

// GetReference returns a reference with the given values converted to an ID.
func GetReference(values ...string) Reference {
	return Reference{
		ID: identifier.From(values...),
	}
}

// IdentifierClaim represents a claim with a string identifier value.
type IdentifierClaim struct {
	CoreClaim

	Prop  Reference `json:"prop"`
	Value string    `json:"value"`
}

// GetProp returns the claim's property reference.
func (c *IdentifierClaim) GetProp() Reference {
	return c.Prop
}

// EqualityKey returns what the claim says (see Claim.EqualityKey).
func (c *IdentifierClaim) EqualityKey(withID, withSub bool) (string, errors.E) {
	return claimEqualityKey(c, "id", withID, withSub)
}

// Validate checks that the identifier claim has a non-empty value and valid confidence.
func (c *IdentifierClaim) Validate() errors.E {
	errE := c.CoreClaim.Validate()
	if errE != nil {
		return errE
	}
	if c.Value == "" {
		return errors.New("empty value")
	}

	return nil
}

// StringClaim represents a claim with a plain string value.
//
// Language of the string, if any, is specified as a sub-claim.
type StringClaim struct {
	CoreClaim

	Prop   Reference `json:"prop"`
	String string    `json:"string"`
}

// GetProp returns the claim's property reference.
func (c *StringClaim) GetProp() Reference {
	return c.Prop
}

// EqualityKey returns what the claim says (see Claim.EqualityKey).
func (c *StringClaim) EqualityKey(withID, withSub bool) (string, errors.E) {
	return claimEqualityKey(c, "string", withID, withSub)
}

// Validate checks that the string claim has a non-empty string and valid confidence.
func (c *StringClaim) Validate() errors.E {
	errE := c.CoreClaim.Validate()
	if errE != nil {
		return errE
	}
	if c.String == "" {
		return errors.New("empty string")
	}

	return nil
}

// HTMLClaim represents a claim with HTML text content.
//
// Language of the string, if any, is specified as a sub-claim.
type HTMLClaim struct {
	CoreClaim

	Prop Reference `json:"prop"`
	HTML string    `json:"html"`
}

// GetProp returns the claim's property reference.
func (c *HTMLClaim) GetProp() Reference {
	return c.Prop
}

// EqualityKey returns what the claim says (see Claim.EqualityKey).
func (c *HTMLClaim) EqualityKey(withID, withSub bool) (string, errors.E) {
	return claimEqualityKey(c, "html", withID, withSub)
}

// Validate checks that the HTML claim has non-empty, canonical HTML and valid
// confidence. Canonical HTML is the fixed point of CanonicalizeHTML (parsing
// the value into the editor schema and serializing it back is the identity);
// any difference indicates a disallowed element/attribute/URL or a non-canonical
// form (mixed-case tags, unquoted attributes, etc.). Callers are expected to
// CanonicalizeHTML the value before constructing the claim.
func (c *HTMLClaim) Validate() errors.E {
	errE := c.CoreClaim.Validate()
	if errE != nil {
		return errE
	}
	if c.HTML == "" {
		return errors.New("empty HTML")
	}
	canonical, errE := IsCanonicalHTML(c.HTML)
	if errE != nil {
		return errE
	}
	if !canonical {
		return errors.New("HTML is not canonical")
	}

	return nil
}

// AmountClaim represents a claim for numeric amount and precision.
//
// Precision is represented as number so that round(amount / precision) * precision == amount.
// For example, 100 represents two digits precision, 60 represents
// minute precision for seconds.
//
// Infinite or NaN amounts are not supported.
//
// Unit of the amount, if any, is specified as a sub-claim.
type AmountClaim struct {
	CoreClaim

	Prop      Reference `json:"prop"`
	Amount    Amount    `json:"amount"`
	Precision float64   `json:"precision"`
}

// GetProp returns the claim's property reference.
func (c *AmountClaim) GetProp() Reference {
	return c.Prop
}

// EqualityKey returns what the claim says (see Claim.EqualityKey).
func (c *AmountClaim) EqualityKey(withID, withSub bool) (string, errors.E) {
	return claimEqualityKey(c, "amount", withID, withSub)
}

// Validate checks that the amount claim has valid amount, precision, and confidence.
func (c *AmountClaim) Validate() errors.E {
	errE := c.CoreClaim.Validate()
	if errE != nil {
		return errE
	}
	if math.IsInf(c.Precision, 0) || math.IsNaN(c.Precision) || c.Precision <= 0 {
		return errors.New("Precision must be a finite positive number")
	}

	return c.Amount.Validate(c.Precision)
}

// AmountIntervalClaim represents a claim for numeric amount interval.
//
// Infinite or NaN amount interval bounds are not supported.
//
// Unit of the amount interval bounds, if any, is specified as a sub-claim.
//
// Only one of FromIs* fields can be set at a time.
// Exactly one of From (non-nil), FromIsUnknown, or FromIsNone must be set.
// From and FromPrecision must be set together or both nil.
// If FromIsUnknown or FromIsNone is true, From and FromPrecision must be nil.
//
// Only one of ToIs* fields can be set at a time.
// Exactly one of To (non-nil), ToIsUnknown, or ToIsNone must be set.
// To and ToPrecision must be set together or both nil.
// If ToIsUnknown or ToIsNone is true, To and ToPrecision must be nil.
type AmountIntervalClaim struct {
	CoreClaim

	Prop Reference `json:"prop"`

	From          *Amount  `json:"from,omitempty"`
	FromPrecision *float64 `json:"fromPrecision,omitempty"`
	FromIsOpen    bool     `json:"fromIsOpen,omitempty"`
	FromIsUnknown bool     `json:"fromIsUnknown,omitempty"`
	FromIsNone    bool     `json:"fromIsNone,omitempty"`

	To          *Amount  `json:"to,omitempty"`
	ToPrecision *float64 `json:"toPrecision,omitempty"`
	ToIsOpen    bool     `json:"toIsOpen,omitempty"`
	ToIsUnknown bool     `json:"toIsUnknown,omitempty"`
	ToIsNone    bool     `json:"toIsNone,omitempty"`
}

// GetProp returns the claim's property reference.
func (c *AmountIntervalClaim) GetProp() Reference {
	return c.Prop
}

// EqualityKey returns what the claim says (see Claim.EqualityKey).
func (c *AmountIntervalClaim) EqualityKey(withID, withSub bool) (string, errors.E) {
	return claimEqualityKey(c, "amountInterval", withID, withSub)
}

// Validate checks that the amount interval claim has valid bounds and valid confidence.
func (c *AmountIntervalClaim) Validate() errors.E {
	errE := c.CoreClaim.Validate()
	if errE != nil {
		return errE
	}

	fromIsCount := 0
	if c.FromIsOpen {
		fromIsCount++
	}
	if c.FromIsUnknown {
		fromIsCount++
	}
	if c.FromIsNone {
		fromIsCount++
	}
	if fromIsCount > 1 {
		return errors.New("only one of FromIsOpen, FromIsUnknown, FromIsNone can be set")
	}
	if (c.From == nil) != (c.FromPrecision == nil) {
		return errors.New("From and FromPrecision must be set together")
	}
	if c.From == nil && !c.FromIsUnknown && !c.FromIsNone {
		return errors.New("one of From, FromIsUnknown, or FromIsNone must be set")
	}
	if c.From != nil && (c.FromIsUnknown || c.FromIsNone) {
		return errors.New("From must not be set when FromIsUnknown or FromIsNone is true")
	}
	if c.FromPrecision != nil {
		if math.IsInf(*c.FromPrecision, 0) || math.IsNaN(*c.FromPrecision) || *c.FromPrecision <= 0 {
			return errors.New("FromPrecision must be finite positive number")
		}
		errE := c.From.Validate(*c.FromPrecision)
		if errE != nil {
			return errE
		}
	}

	toIsCount := 0
	if c.ToIsOpen {
		toIsCount++
	}
	if c.ToIsUnknown {
		toIsCount++
	}
	if c.ToIsNone {
		toIsCount++
	}
	if toIsCount > 1 {
		return errors.New("only one of ToIsOpen, ToIsUnknown, ToIsNone can be set")
	}
	if (c.To == nil) != (c.ToPrecision == nil) {
		return errors.New("To and ToPrecision must be set together")
	}
	if c.To == nil && !c.ToIsUnknown && !c.ToIsNone {
		return errors.New("one of To, ToIsUnknown, or ToIsNone must be set")
	}
	if c.To != nil && (c.ToIsUnknown || c.ToIsNone) {
		return errors.New("To must not be set when ToIsUnknown or ToIsNone is true")
	}
	if c.ToPrecision != nil {
		if math.IsInf(*c.ToPrecision, 0) || math.IsNaN(*c.ToPrecision) || *c.ToPrecision <= 0 {
			return errors.New("ToPrecision must be finite positive number")
		}
		errE := c.To.Validate(*c.ToPrecision)
		if errE != nil {
			return errE
		}
	}

	// Empty-interval check. The swap criterion matches convertAmountInterval,
	// so the orientation here is the same as the indexed range.
	//
	// When both bounds share the same precision, the directed-decreasing
	// interpretation is unambiguous, so we use the simpler value-based
	// criterion: swap iff fromValue > toValue. After the swap the
	// orientation is ascending and the empty check is a forward
	// start(from) >= end(to).
	//
	// When precisions differ, value comparison would conflict with the
	// "precision-coarsening" pattern (e.g. from=2025-10-21 day, to=2025
	// year, where the user means "from this day through end of year"). In
	// that case we fall back to the un-swapped-empty criterion: only swap
	// when the un-swapped form is empty (start(from) >= end(to)). If the
	// swapped form is also empty, the interval is genuinely empty.
	if c.From != nil && c.To != nil && c.FromPrecision != nil && c.ToPrecision != nil { //nolint:nestif
		if *c.FromPrecision == *c.ToPrecision {
			fromValue, errE := c.From.Float64(*c.FromPrecision)
			if errE != nil {
				return errE
			}
			toValue, errE := c.To.Float64(*c.ToPrecision)
			if errE != nil {
				return errE
			}
			loVal, loIsOpen := c.From, c.FromIsOpen
			hiVal, hiIsOpen := c.To, c.ToIsOpen
			if fromValue > toValue {
				loVal, loIsOpen = c.To, c.ToIsOpen
				hiVal, hiIsOpen = c.From, c.FromIsOpen
			}
			start, errE := loVal.WindowStartFloat64(*c.FromPrecision, loIsOpen)
			if errE != nil {
				return errE
			}
			end, errE := hiVal.WindowEndFloat64(*c.FromPrecision, hiIsOpen)
			if errE != nil {
				return errE
			}
			if start >= end {
				return errors.New("interval is empty")
			}
		} else {
			start, errE := c.From.WindowStartFloat64(*c.FromPrecision, c.FromIsOpen)
			if errE != nil {
				return errE
			}
			end, errE := c.To.WindowEndFloat64(*c.ToPrecision, c.ToIsOpen)
			if errE != nil {
				return errE
			}
			if start >= end {
				start, errE = c.To.WindowStartFloat64(*c.ToPrecision, c.ToIsOpen)
				if errE != nil {
					return errE
				}
				end, errE = c.From.WindowEndFloat64(*c.FromPrecision, c.FromIsOpen)
				if errE != nil {
					return errE
				}
				if start >= end {
					return errors.New("interval is empty")
				}
			}
		}
	}

	return nil
}

// TimeClaim represents a claim for time and precision.
type TimeClaim struct {
	CoreClaim

	Prop      Reference     `json:"prop"`
	Time      Time          `json:"time"`
	Precision TimePrecision `json:"precision"`
}

// EqualityKey returns what the claim says (see Claim.EqualityKey).
func (t *TimeClaim) EqualityKey(withID, withSub bool) (string, errors.E) {
	return claimEqualityKey(t, "time", withID, withSub)
}

// GetProp returns the claim's property reference.
func (t *TimeClaim) GetProp() Reference {
	return t.Prop
}

// Validate checks that the time claim has a valid precision, time, and valid confidence.
func (t *TimeClaim) Validate() errors.E {
	errE := t.CoreClaim.Validate()
	if errE != nil {
		return errE
	}
	if t.Precision < TimePrecisionGigaYears || t.Precision > TimePrecisionNanosecond {
		return errors.New("unknown Precision")
	}

	return t.Time.Validate(t.Precision)
}

// TimeIntervalClaim represents a claim for time interval.
type TimeIntervalClaim struct {
	CoreClaim

	Prop Reference `json:"prop"`

	From          *Time          `json:"from,omitempty"`
	FromPrecision *TimePrecision `json:"fromPrecision,omitempty"`
	FromIsOpen    bool           `json:"fromIsOpen,omitempty"`
	FromIsUnknown bool           `json:"fromIsUnknown,omitempty"`
	FromIsNone    bool           `json:"fromIsNone,omitempty"`

	To          *Time          `json:"to,omitempty"`
	ToPrecision *TimePrecision `json:"toPrecision,omitempty"`
	ToIsOpen    bool           `json:"toIsOpen,omitempty"`
	ToIsUnknown bool           `json:"toIsUnknown,omitempty"`
	ToIsNone    bool           `json:"toIsNone,omitempty"`
}

// GetProp returns the claim's property reference.
func (c *TimeIntervalClaim) GetProp() Reference {
	return c.Prop
}

// EqualityKey returns what the claim says (see Claim.EqualityKey).
func (c *TimeIntervalClaim) EqualityKey(withID, withSub bool) (string, errors.E) {
	return claimEqualityKey(c, "timeInterval", withID, withSub)
}

// Validate checks that the time interval claim has valid bounds and valid confidence.
func (c *TimeIntervalClaim) Validate() errors.E {
	errE := c.CoreClaim.Validate()
	if errE != nil {
		return errE
	}

	fromIsCount := 0
	if c.FromIsOpen {
		fromIsCount++
	}
	if c.FromIsUnknown {
		fromIsCount++
	}
	if c.FromIsNone {
		fromIsCount++
	}
	if fromIsCount > 1 {
		return errors.New("only one of FromIsOpen, FromIsUnknown, FromIsNone can be set")
	}
	if (c.From == nil) != (c.FromPrecision == nil) {
		return errors.New("From and FromPrecision must be set together")
	}
	if c.From == nil && !c.FromIsUnknown && !c.FromIsNone {
		return errors.New("one of From, FromIsUnknown, or FromIsNone must be set")
	}
	if c.From != nil && (c.FromIsUnknown || c.FromIsNone) {
		return errors.New("From must not be set when FromIsUnknown or FromIsNone is true")
	}
	if c.FromPrecision != nil {
		if *c.FromPrecision < TimePrecisionGigaYears || *c.FromPrecision > TimePrecisionNanosecond {
			return errors.New("unknown FromPrecision")
		}
		errE := c.From.Validate(*c.FromPrecision)
		if errE != nil {
			return errE
		}
	}

	toIsCount := 0
	if c.ToIsOpen {
		toIsCount++
	}
	if c.ToIsUnknown {
		toIsCount++
	}
	if c.ToIsNone {
		toIsCount++
	}
	if toIsCount > 1 {
		return errors.New("only one of ToIsOpen, ToIsUnknown, ToIsNone can be set")
	}
	if (c.To == nil) != (c.ToPrecision == nil) {
		return errors.New("To and ToPrecision must be set together")
	}
	if c.To == nil && !c.ToIsUnknown && !c.ToIsNone {
		return errors.New("one of To, ToIsUnknown, or ToIsNone must be set")
	}
	if c.To != nil && (c.ToIsUnknown || c.ToIsNone) {
		return errors.New("To must not be set when ToIsUnknown or ToIsNone is true")
	}
	if c.ToPrecision != nil {
		if *c.ToPrecision < TimePrecisionGigaYears || *c.ToPrecision > TimePrecisionNanosecond {
			return errors.New("unknown ToPrecision")
		}
		errE := c.To.Validate(*c.ToPrecision)
		if errE != nil {
			return errE
		}
	}

	// Empty-interval check. Same dual criterion as AmountIntervalClaim.Validate:
	// for same precision, swap on value (fromValue > toValue) then forward
	// empty check; for different precision, swap iff un-swapped form is
	// empty, with a swapped retry. Matches convertTimeInterval.
	if c.From != nil && c.To != nil && c.FromPrecision != nil && c.ToPrecision != nil { //nolint:nestif
		if *c.FromPrecision == *c.ToPrecision {
			fromValue, errE := c.From.Float64(*c.FromPrecision, nil)
			if errE != nil {
				return errE
			}
			toValue, errE := c.To.Float64(*c.ToPrecision, nil)
			if errE != nil {
				return errE
			}
			loVal, loIsOpen := c.From, c.FromIsOpen
			hiVal, hiIsOpen := c.To, c.ToIsOpen
			if fromValue > toValue {
				loVal, loIsOpen = c.To, c.ToIsOpen
				hiVal, hiIsOpen = c.From, c.FromIsOpen
			}
			start, errE := loVal.WindowStartFloat64(*c.FromPrecision, loIsOpen)
			if errE != nil {
				return errE
			}
			end, errE := hiVal.WindowEndFloat64(*c.FromPrecision, hiIsOpen)
			if errE != nil {
				return errE
			}
			if start >= end {
				return errors.New("interval is empty")
			}
		} else {
			start, errE := c.From.WindowStartFloat64(*c.FromPrecision, c.FromIsOpen)
			if errE != nil {
				return errE
			}
			end, errE := c.To.WindowEndFloat64(*c.ToPrecision, c.ToIsOpen)
			if errE != nil {
				return errE
			}
			if start >= end {
				start, errE = c.To.WindowStartFloat64(*c.ToPrecision, c.ToIsOpen)
				if errE != nil {
					return errE
				}
				end, errE = c.From.WindowEndFloat64(*c.FromPrecision, c.FromIsOpen)
				if errE != nil {
					return errE
				}
				if start >= end {
					return errors.New("interval is empty")
				}
			}
		}
	}

	return nil
}

// LinkClaim represents a claim with an IRI (Internationalized Resource Identifier) value.
type LinkClaim struct {
	CoreClaim

	Prop Reference `json:"prop"`
	IRI  string    `json:"iri"`
}

// GetProp returns the claim's property reference.
func (c *LinkClaim) GetProp() Reference {
	return c.Prop
}

// EqualityKey returns what the claim says (see Claim.EqualityKey).
func (c *LinkClaim) EqualityKey(withID, withSub bool) (string, errors.E) {
	return claimEqualityKey(c, "link", withID, withSub)
}

// Validate checks that the link claim has an IRI in the allowed form
// and valid confidence. Allowed-IRI rules match the frontend's parseUrl.
func (c *LinkClaim) Validate() errors.E {
	errE := c.CoreClaim.Validate()
	if errE != nil {
		return errE
	}
	return validateURL(c.IRI, true)
}

// ReferenceClaim represents a claim that relates this document to another document.
type ReferenceClaim struct {
	CoreClaim

	Prop Reference `json:"prop"`
	To   Reference `json:"to"`
}

// GetProp returns the claim's property reference.
func (c *ReferenceClaim) GetProp() Reference {
	return c.Prop
}

// EqualityKey returns what the claim says (see Claim.EqualityKey).
func (c *ReferenceClaim) EqualityKey(withID, withSub bool) (string, errors.E) {
	return claimEqualityKey(c, "ref", withID, withSub)
}

// HasClaim represents a claim with just a property.
//
// It can also be used for nested claims.
type HasClaim struct {
	CoreClaim

	Prop Reference `json:"prop"`
}

// GetProp returns the claim's property reference.
func (c *HasClaim) GetProp() Reference {
	return c.Prop
}

// EqualityKey returns what the claim says (see Claim.EqualityKey).
func (c *HasClaim) EqualityKey(withID, withSub bool) (string, errors.E) {
	return claimEqualityKey(c, "has", withID, withSub)
}

// NoneClaim represents a claim that explicitly states no value exists for a property.
type NoneClaim struct {
	CoreClaim

	Prop Reference `json:"prop"`
}

// GetProp returns the claim's property reference.
func (c *NoneClaim) GetProp() Reference {
	return c.Prop
}

// EqualityKey returns what the claim says (see Claim.EqualityKey).
func (c *NoneClaim) EqualityKey(withID, withSub bool) (string, errors.E) {
	return claimEqualityKey(c, "none", withID, withSub)
}

// UnknownClaim represents a claim where the value for a property is known to exist but is unknown.
type UnknownClaim struct {
	CoreClaim

	Prop Reference `json:"prop"`
}

// GetProp returns the claim's property reference.
func (c *UnknownClaim) GetProp() Reference {
	return c.Prop
}

// EqualityKey returns what the claim says (see Claim.EqualityKey).
func (c *UnknownClaim) EqualityKey(withID, withSub bool) (string, errors.E) {
	return claimEqualityKey(c, "unknown", withID, withSub)
}
