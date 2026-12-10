package model

import "time"

// InferenceRequestTimeout bounds one model inference request, including response streaming.
const InferenceRequestTimeout = 5 * time.Minute
