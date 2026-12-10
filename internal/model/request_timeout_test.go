package model

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProviderInferenceRequestTimeouts(t *testing.T) {
	openAI, err := NewOpenAI("https://model.example/v1", "fixture-model", "fixture-key", "", nil)
	require.NoError(t, err)
	assert.Equal(t, 5*time.Minute, openAI.http.Timeout)

	ark, err := NewArkPlanInference("fixture-model", "fixture-key", "", nil)
	require.NoError(t, err)
	assert.Equal(t, 5*time.Minute, ark.http.Timeout)

	gemini, err := NewGemini(geminiFixtureKey, nil)
	require.NoError(t, err)
	assert.Equal(t, InferenceRequestTimeout, gemini.http.Timeout)

	copilot := NewCopilotSession(t.TempDir())
	assert.Equal(t, 90*time.Second, copilot.client.Timeout, "control-plane timeout")
	inference := copilot.inferenceSession()
	assert.Equal(t, 5*time.Minute, inference.client.Timeout, "inference timeout")
	assert.Equal(t, 90*time.Second, copilot.client.Timeout, "inference must not change control-plane timeout")
}
