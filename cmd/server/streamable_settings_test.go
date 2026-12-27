package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStreamableStatelessSettings(t *testing.T) {
	tests := []struct {
		name      string
		transport string
		flagVal   bool
		flagSet   bool
		envVal    string
		want      bool
		wantWarn  string
		wantErr   string
	}{
		{
			name:      "unset flag and env defaults to stateful",
			transport: "streamable",
		},
		{
			name:      "whitespace-only env defaults to stateful",
			transport: "streamable",
			envVal:    "   ",
		},
		{
			name:      "flag true enables stateless on streamable",
			transport: "streamable",
			flagVal:   true,
			flagSet:   true,
			want:      true,
		},
		{
			name:      "flag false overrides env true",
			transport: "streamable",
			flagVal:   false,
			flagSet:   true,
			envVal:    "true",
			want:      false,
		},
		{
			name:      "env true enables stateless",
			transport: "streamable",
			envVal:    "true",
			want:      true,
		},
		{
			name:      "env 1 enables stateless",
			transport: "streamable",
			envVal:    "1",
			want:      true,
		},
		{
			name:      "env trimmed uppercase TRUE enables stateless",
			transport: "streamable",
			envVal:    " TRUE ",
			want:      true,
		},
		{
			name:      "env false keeps stateful",
			transport: "streamable",
			envVal:    "false",
			want:      false,
		},
		{
			name:      "env 0 keeps stateful",
			transport: "streamable",
			envVal:    "0",
			want:      false,
		},
		{
			name:      "invalid env fails closed on streamable",
			transport: "streamable",
			envVal:    "yes",
			wantErr:   "DB_MCP_STATELESS",
		},
		{
			name:      "invalid env ignored on stdio",
			transport: "stdio",
			envVal:    "yes",
		},
		{
			name:      "flag true warns and is ignored on stdio",
			transport: "stdio",
			flagVal:   true,
			flagSet:   true,
			wantWarn:  "DB_MCP_STATELESS",
		},
		{
			name:      "env true warns and is ignored on sse",
			transport: "sse",
			envVal:    "true",
			wantWarn:  "DB_MCP_STATELESS",
		},
		{
			name:      "env false is silent on stdio",
			transport: "stdio",
			envVal:    "false",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, warn, err := streamableStatelessSettings(tc.transport, tc.flagVal, tc.flagSet, tc.envVal)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			if tc.wantWarn == "" {
				assert.Empty(t, warn)
			} else {
				assert.Contains(t, warn, tc.wantWarn)
			}
		})
	}
}
