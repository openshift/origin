package v1

// SecretReference identifies a Secret by its namespace and name.
type SecretReference struct {
	// namespace is the metadata.namespace of the upstream Secret.
	// When set, must be between 1 and 63 characters and a lowercase RFC 1123
	// label: lowercase alphanumeric characters or '-', starting with an
	// alphabetic character and ending with an alphanumeric character.
	// This field is required.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z]([-a-z0-9]*[a-z0-9])?$')",message="namespace must be a lowercase RFC 1123 label"
	// +required
	Namespace string `json:"namespace,omitempty"`

	// name is the metadata.name of the Secret holding the
	// certificate in its "tls.crt" key.
	// Must be between 1 and 253 characters and a lowercase RFC 1123
	// subdomain: alphanumeric characters, '-' or '.', starting and ending
	// with an alphanumeric character.
	// This field is required.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$')",message="name must be a lowercase RFC 1123 subdomain"
	// +required
	Name string `json:"name,omitempty"`
}

// ConfigMapReference identifies a ConfigMap by its namespace and name.
type ConfigMapReference struct {
	// namespace is the metadata.namespace of the upstream ConfigMap.
	// When set, must be between 1 and 63 characters and a lowercase RFC 1123
	// label: lowercase alphanumeric characters or '-', starting with an
	// alphabetic character and ending with an alphanumeric character.
	// This field is required.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z]([-a-z0-9]*[a-z0-9])?$')",message="namespace must be a lowercase RFC 1123 label"
	// +required
	Namespace string `json:"namespace,omitempty"`

	// name is the metadata.name of the upstream ConfigMap holding the
	// user-supplied CA material (for example user-ca-bundle).
	// Must be between 1 and 253 characters and a lowercase RFC 1123
	// subdomain: alphanumeric characters, '-' or '.', starting and ending
	// with an alphanumeric character.
	// This field is required.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$')",message="name must be a lowercase RFC 1123 subdomain"
	// +required
	Name string `json:"name,omitempty"`
}

// SigningCertificateDefinitionReference references an upstream SigningCertificateDefinition
// coalesced into a CABundle.
type SigningCertificateDefinitionReference struct {
	// name is the metadata.name of the upstream SigningCertificateDefinition.
	// Must be between 1 and 253 characters and a lowercase RFC 1123
	// subdomain: alphanumeric characters, '-' or '.', starting and ending
	// with an alphanumeric character.
	// This field is required.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$')",message="name must be a lowercase RFC 1123 subdomain"
	// +required
	Name string `json:"name,omitempty"`
}

// SigningCertificateReference references an upstream SigningCertificate.
type SigningCertificateReference struct {
	// name is the metadata.name of the upstream SigningCertificate.
	// Must be between 1 and 253 characters and a lowercase RFC 1123
	// subdomain: alphanumeric characters, '-' or '.', starting and ending
	// with an alphanumeric character.
	// This field is required.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$')",message="name must be a lowercase RFC 1123 subdomain"
	// +required
	Name string `json:"name,omitempty"`
}

// CABundleDefinitionReference references a nested, aggregated CABundleDefinition coalesced
// into a CABundle.
type CABundleDefinitionReference struct {
	// name is the metadata.name of the nested CABundleDefinition.
	// Must be between 1 and 253 characters and a lowercase RFC 1123
	// subdomain: alphanumeric characters, '-' or '.', starting and ending
	// with an alphanumeric character.
	// This field is required.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$')",message="name must be a lowercase RFC 1123 subdomain"
	// +required
	Name string `json:"name,omitempty"`
}

// CABundleReference references a nested, aggregated CABundle.
type CABundleReference struct {
	// name is the metadata.name of the nested CABundle.
	// Must be between 1 and 253 characters and a lowercase RFC 1123
	// subdomain: alphanumeric characters, '-' or '.', starting and ending
	// with an alphanumeric character.
	// This field is required.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$')",message="name must be a lowercase RFC 1123 subdomain"
	// +required
	Name string `json:"name,omitempty"`
}

// LeafCertificateDefinitionReference identifies a LeafCertificateDefinition by name.
type LeafCertificateDefinitionReference struct {
	// name is the metadata.name of the LeafCertificateDefinition that this references.
	// Must be between 1 and 253 characters and a lowercase RFC 1123
	// subdomain: alphanumeric characters, '-' or '.', starting and ending
	// with an alphanumeric character.
	// This field is required.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$')",message="name must be a lowercase RFC 1123 subdomain"
	// +required
	Name string `json:"name,omitempty"`
}

// SHA256Digest is a lowercase hexadecimal SHA-256 digest identifying PKI material.
// Certificate thumbprints hash the DER-encoded certificate. Bundle thumbprints
// use the canonical digest described by CABundleSpec. A thumbprint contains
// exactly 64 characters drawn from 0-9 and a-f.
// +kubebuilder:validation:MinLength=64
// +kubebuilder:validation:MaxLength=64
// +kubebuilder:validation:XValidation:rule="self.matches('^[0-9a-f]{64}$')",message="must be a lowercase hexadecimal SHA-256 digest: exactly 64 characters drawn from 0-9 and a-f"
type SHA256Digest string
