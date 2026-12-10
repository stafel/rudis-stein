package model

// BaseVersions is what each service runs when the story starts.
//
// The numbers are per service on purpose: one global version on every resource
// is the same tell as no version at all - a mail server, a Postgres and a CI
// system never share a release number. The catalogue lives here, with the rest of
// the vocabulary, because three layers need it: the resource (service.version),
// the pod name (a release is a new pod) and the answer key.
var BaseVersions = map[string]string{
	ServiceShopWeb:         "v1.3.9",
	ServiceShopAPI:         "v1.3.9",
	ServiceCatalog:         "v1.3.9",
	ServiceCart:            "v1.3.9",
	ServiceCheckout:        "v1.3.9",
	ServiceCustomerAccount: "v1.3.9",
	ServiceMailRelay:       "v1.2.3",
	ServiceMail01:          "3.7.4",  // Postfix
	ServicePostgres:        "16.4",   // PostgreSQL
	ServiceDelivery:        "17.5.1", // GitLab
	ServiceTicketing:       "6.4.1",  // Zammad
	ServiceNewsletter:      "v1.3.9",
	ServiceKubeState:       "2.13.0",
}

// BaseVersion is the version a service runs before any release in the story.
func BaseVersion(service string) string {
	if v, ok := BaseVersions[service]; ok {
		return v
	}
	return "v1.3.9"
}
