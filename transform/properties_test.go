package transform_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/peerdb/peerdb/core"
	"gitlab.com/peerdb/peerdb/transform"
)

//nolint:exhaustruct_v5
func TestMnemonics(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		documents []any
		expected  map[string][]string
		wantError bool
		errorMsg  string
	}{
		{
			name:      "EmptySlice",
			documents: []any{},
			expected:  map[string][]string{},
			wantError: false,
		},
		{
			name: "SingleProperty",
			documents: []any{
				&core.Property{
					Mnemonic: "NAME",
					ID:       []string{"prop1"},
				},
			},
			expected: map[string][]string{
				"NAME": {"prop1"},
			},
			wantError: false,
		},
		{
			name: "MultipleProperties",
			documents: []any{
				&core.Property{
					Mnemonic: "NAME",
					ID:       []string{"prop1"},
				},
				&core.Property{
					Mnemonic: "AGE",
					ID:       []string{"prop2"},
				},
				&core.Property{
					Mnemonic: "EMAIL",
					ID:       []string{"prop3"},
				},
			},
			expected: map[string][]string{
				"NAME":  {"prop1"},
				"AGE":   {"prop2"},
				"EMAIL": {"prop3"},
			},
			wantError: false,
		},
		{
			name: "PropertyWithoutMnemonic",
			documents: []any{
				&core.Property{
					Mnemonic: "",
					ID:       []string{"prop1"},
				},
				&core.Property{
					Mnemonic: "NAME",
					ID:       []string{"prop2"},
				},
			},
			expected: map[string][]string{
				"NAME": {"prop2"},
			},
			wantError: false,
		},
		{
			name: "PropertyWithoutID",
			documents: []any{
				&core.Property{
					Mnemonic: "NAME",
					ID:       []string{},
				},
				&core.Property{
					Mnemonic: "AGE",
					ID:       []string{"prop2"},
				},
			},
			expected: map[string][]string{
				"AGE": {"prop2"},
			},
			wantError: false,
		},
		{
			name: "PropertyWithNilID",
			documents: []any{
				&core.Property{
					Mnemonic: "NAME",
					ID:       nil,
				},
				&core.Property{
					Mnemonic: "AGE",
					ID:       []string{"prop2"},
				},
			},
			expected: map[string][]string{
				"AGE": {"prop2"},
			},
			wantError: false,
		},
		{
			name: "DuplicateMnemonic",
			documents: []any{
				&core.Property{
					Mnemonic: "NAME",
					ID:       []string{"prop1"},
				},
				&core.Property{
					Mnemonic: "NAME",
					ID:       []string{"prop2"},
				},
			},
			expected:  nil,
			wantError: true,
			errorMsg:  "duplicate mnemonic",
		},
		{
			name: "MixedDocumentTypes",
			documents: []any{
				&core.Property{
					Mnemonic: "NAME",
					ID:       []string{"prop1"},
				},
				"not a property",
				123,
				&core.Property{
					Mnemonic: "AGE",
					ID:       []string{"prop2"},
				},
			},
			expected: map[string][]string{
				"NAME": {"prop1"},
				"AGE":  {"prop2"},
			},
			wantError: false,
		},
		{
			name: "NonPropertyDocuments",
			documents: []any{
				"string",
				123,
				map[string]string{"key": "value"},
			},
			expected:  map[string][]string{},
			wantError: false,
		},
		{
			name: "PropertyWithMultiPartID",
			documents: []any{
				&core.Property{
					Mnemonic: "COMPLEX_ID",
					ID:       []string{"part1", "part2", "part3"},
				},
			},
			expected: map[string][]string{
				"COMPLEX_ID": {"part1", "part2", "part3"},
			},
			wantError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result, errE := transform.Mnemonics(t.Context(), tt.documents)

			if tt.wantError {
				assert.EqualError(t, errE, tt.errorMsg)
				assert.Nil(t, result)
			} else {
				require.NoError(t, errE, "% -+#.1v", errE)
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}

//nolint:exhaustruct_v5
func TestMnemonics_ContextCancelled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	docs := []any{
		&core.Property{
			Mnemonic: "NAME",
			ID:       []string{"p1"},
		},
	}

	_, errE := transform.Mnemonics(ctx, docs)
	require.Error(t, errE)
	assert.ErrorIs(t, errE, context.Canceled)
}

func TestMnemonics_NonStringMnemonic(t *testing.T) {
	t.Parallel()

	// A struct with a non-string Mnemonic field causes an error.
	type PropertyWithIntMnemonic struct {
		Mnemonic int
		ID       []string
	}

	docs := []any{
		&PropertyWithIntMnemonic{
			Mnemonic: 42,
			ID:       []string{"prop1"},
		},
	}

	_, errE := transform.Mnemonics(t.Context(), docs)
	require.Error(t, errE)
	assert.EqualError(t, errE, "expected string for mnemonic")
}

func TestMnemonics_IDNotStringSlice(t *testing.T) {
	t.Parallel()

	// A struct with a non-[]string ID field causes an error.
	type PropertyWithIntID struct {
		Mnemonic string
		ID       int
	}

	docs := []any{
		&PropertyWithIntID{
			Mnemonic: "NAME",
			ID:       42,
		},
	}

	_, errE := transform.Mnemonics(t.Context(), docs)
	require.Error(t, errE)
	assert.EqualError(t, errE, "expected []string for ID")
}

func TestMnemonics_NoIDField(t *testing.T) {
	t.Parallel()

	// A struct with a Mnemonic field but no ID field is skipped without error.
	type PropertyNoID struct {
		Mnemonic string
	}

	docs := []any{
		&PropertyNoID{Mnemonic: "NAME"},
	}

	result, errE := transform.Mnemonics(t.Context(), docs)
	require.NoError(t, errE, "% -+#.1v", errE)
	assert.Empty(t, result)
}
