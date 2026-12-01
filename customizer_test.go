package peerdb_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gitlab.com/tozd/go/errors"

	"gitlab.com/peerdb/peerdb"
	internalSite "gitlab.com/peerdb/peerdb/internal/site"
)

// TestCustomizerSiteDefaultsValidate verifies that Globals.Validate runs SiteDefaults on every configured
// site before the site is validated, so the hook sees the raw configured state and the values it sets are
// validated, and that a SiteDefaults error aborts validation.
func TestCustomizerSiteDefaultsValidate(t *testing.T) {
	t.Parallel()

	newGlobals := func() *peerdb.Globals {
		return &peerdb.Globals{ //nolint:exhaustruct_v5
			Sites: []internalSite.Site{
				{ //nolint:exhaustruct_v5
					Domain: "localhost",
				},
			},
		}
	}

	globals := newGlobals()
	globals.Customize = peerdb.Customizer{ //nolint:exhaustruct_v5
		SiteDefaults: func(site *peerdb.Site) errors.E {
			// SiteDefaults runs before validation: visibility is still the raw (empty) configured
			// state, not yet defaulted by validation.
			assert.Empty(t, site.Visibility)
			site.Title = "Customized"
			return nil
		},
	}
	err := globals.Validate()
	require.NoError(t, err)
	assert.Equal(t, "Customized", globals.Sites[0].Title)
	// Validation ran after SiteDefaults and defaulted the empty visibility.
	require.Len(t, globals.Sites[0].Visibility, 1)
	assert.Equal(t, internalSite.AllVisibilityLevel, globals.Sites[0].Visibility[0].Name)

	globals = newGlobals()
	globals.Customize = peerdb.Customizer{ //nolint:exhaustruct_v5
		SiteDefaults: func(_ *peerdb.Site) errors.E {
			return errors.New("test error")
		},
	}
	err = globals.Validate()
	assert.ErrorContains(t, err, "test error")
}

// TestCustomizerSiteDefaultsIdempotent verifies that repeated validation of the same configuration is
// equivalent to validating it once, which is what the SiteDefaults contract relies on: Kong calls Validate
// on Globals both as the embedded struct and as the grammar root it is embedded into, so SiteDefaults runs
// more than once per site, and a consumer which builds Globals in code calls Validate itself.
func TestCustomizerSiteDefaultsIdempotent(t *testing.T) {
	t.Parallel()

	calls := 0
	newGlobals := func() *peerdb.Globals {
		globals := &peerdb.Globals{ //nolint:exhaustruct_v5
			Sites: []internalSite.Site{
				{ //nolint:exhaustruct_v5
					Domain: "localhost",
				},
			},
		}
		globals.Customize = peerdb.Customizer{ //nolint:exhaustruct_v5
			SiteDefaults: func(site *peerdb.Site) errors.E {
				calls++
				// A guarded append, which is how a customizer extends a defaulted slice without
				// duplicating its entry when it is applied again.
				if !slices.Contains(site.Features.HiddenFacetProperties, "TEST_PROPERTY") {
					site.Features.HiddenFacetProperties = append(site.Features.HiddenFacetProperties, "TEST_PROPERTY")
				}
				site.Title = "Customized"
				return nil
			},
		}
		return globals
	}

	once := newGlobals()
	err := once.Validate()
	require.NoError(t, err)
	assert.Equal(t, 1, calls)

	repeated := newGlobals()
	for range 3 {
		err = repeated.Validate()
		require.NoError(t, err)
	}
	assert.Equal(t, 4, calls)

	assert.Equal(t, once.Sites, repeated.Sites)

	// The customizer's guarded append added its property exactly once across the repeated validations.
	count := 0
	for _, property := range repeated.Sites[0].Features.HiddenFacetProperties {
		if property == "TEST_PROPERTY" {
			count++
		}
	}
	assert.Equal(t, 1, count)
}

// TestCustomizerInitSites verifies that InitSites applies SiteDefaults to the default site synthesized when
// no sites are configured and that a SiteDefaults error propagates.
func TestCustomizerInitSites(t *testing.T) {
	t.Parallel()

	globals := &peerdb.Globals{ //nolint:exhaustruct_v5
		Postgres: peerdb.PostgresConfig{ //nolint:exhaustruct_v5
			Schema: "testschema",
		},
		Elastic: peerdb.ElasticConfig{ //nolint:exhaustruct_v5
			IndexPrefix: "testindex",
		},
	}
	globals.Customize = peerdb.Customizer{ //nolint:exhaustruct_v5
		SiteDefaults: func(site *peerdb.Site) errors.E {
			site.Title = "Customized"
			return nil
		},
	}
	errE := peerdb.InitSites(globals)
	require.NoError(t, errE, "% -+#.1v", errE)
	require.Len(t, globals.Sites, 1)
	assert.Equal(t, "Customized", globals.Sites[0].Title)
	assert.Equal(t, "testschema", globals.Sites[0].Schema)
	assert.Equal(t, "testindex", globals.Sites[0].IndexPrefix)
	// The synthesized site is validated as well: validation defaulted the empty visibility.
	require.Len(t, globals.Sites[0].Visibility, 1)
	assert.Equal(t, internalSite.AllVisibilityLevel, globals.Sites[0].Visibility[0].Name)

	globals.Sites = nil
	globals.Customize.SiteDefaults = func(_ *peerdb.Site) errors.E {
		return errors.New("test error")
	}
	errE = peerdb.InitSites(globals)
	assert.ErrorContains(t, errE, "test error")
}
