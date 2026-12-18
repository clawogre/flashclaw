package chatcommands

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParse(t *testing.T) {
	for _, tt := range []struct {
		text string
		name Name
		args string
	}{
		{"/new", New, ""},
		{"  /compact \t", Compact, ""},
		{"/model model/value", Models, "model/value"},
		{"/models\t ignored", Models, "ignored"},
		{"/tickers\nremove report", Tickers, "remove report"},
		{"/providers\u3000arg\targ", Providers, "arg\targ"},
		{"/debug ignored", Debug, "ignored"},
		{"/tmp/report.png", "", ""},
		{"/models/foo", "", ""},
		{"/newer args", "", ""},
		{"/models@handle", "", ""},
		{"prefix /new", "", ""},
	} {
		t.Run(tt.text, func(t *testing.T) {
			got, args := Parse(tt.text)
			assert.Equal(t, tt.name, got)
			assert.Equal(t, tt.args, args)
		})
	}
}
