package ark

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestManagementSignature(t *testing.T) {
	const body = `{"Edition":"personal"}`
	m := NewManagement("fixture-ak", "fixture-sk", "fixture-plan-key")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		managementEndpoint+"?Action=ListArkAgentPlanModel&Version=2024-01-01", strings.NewReader(body))
	require.NoError(t, err)
	now := time.Date(2026, 12, 4, 9, 2, 3, 0, time.FixedZone("fixture", 8*60*60))
	m.sign(req, body, now)
	// The expected digest and signature were generated independently with Python hashlib and hmac.
	assert.Equal(t, "20261204T010203Z", req.Header.Get("X-Date"))
	assert.Equal(t, "be6aff1f0d67674666086588f30ec531d8263e1e138de36a505ed26a4b90dd80",
		req.Header.Get("X-Content-Sha256"))
	assert.Equal(t, "HMAC-SHA256 Credential=fixture-ak/20261204/cn-beijing/ark/request, "+
		"SignedHeaders=content-type;host;x-content-sha256;x-date, "+
		"Signature=62d8352bf695e1f408c29c8cd724674facf4567619e99ea56ae9d1429c504bbe",
		req.Header.Get("Authorization"))
}
