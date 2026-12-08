package stripe

import "fmt"

// CredentialPayload is the payload of a Stripe charge Credential.
type CredentialPayload struct {
	// SPT is the Shared Payment Token the server charges.
	SPT string
	// ExternalID echoes the Challenge's externalId, binding the Credential
	// to that charge; nil leaves it out.
	ExternalID *string
}

// Map returns the payload as a Credential payload map.
func (p CredentialPayload) Map() map[string]any {
	payload := map[string]any{"spt": p.SPT}
	if p.ExternalID != nil {
		payload["externalId"] = *p.ExternalID
	}
	return payload
}

// ParseCredentialPayload reads a Stripe charge Credential's payload. spt must
// be a non-empty string and externalId, when present, a string.
func ParseCredentialPayload(payload map[string]any) (CredentialPayload, error) {
	spt, ok := payload["spt"].(string)
	if !ok || spt == "" {
		return CredentialPayload{}, fmt.Errorf("stripe: missing or malformed spt")
	}
	parsed := CredentialPayload{SPT: spt}
	if raw, present := payload["externalId"]; present && raw != nil {
		externalID, ok := raw.(string)
		if !ok {
			return CredentialPayload{}, fmt.Errorf("stripe: externalId must be a string")
		}
		parsed.ExternalID = &externalID
	}
	return parsed, nil
}
