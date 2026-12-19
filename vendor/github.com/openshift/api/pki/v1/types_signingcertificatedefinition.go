package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=signingcertificatedefinitions,scope=Cluster
// +kubebuilder:subresource:status
// +openshift:api-approved.openshift.io=https://github.com/openshift/api/pull/3233
// +openshift:file-pattern=cvoRunLevel=0000_10,operatorName=pki-operator,operatorOrdering=01
// +openshift:enable:FeatureGate=ClusterWideCertRotation
// +openshift:compatibility-gen:level=1

// SigningCertificateDefinition represents a signing certificate definition.
//
// Compatibility level 1: Stable within a major release for a minimum of 12 months or 3 minor releases (whichever is longer).
type SigningCertificateDefinition struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is the standard object's metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the required desired configuration of the signing certificate definition.
	// +required
	Spec *SigningCertificateDefinitionSpec `json:"spec,omitempty"`

	// status is the observed state of the signing certificate definition.
	// It is optional and, when omitted, no state has been observed yet.
	// +optional
	Status *SigningCertificateDefinitionStatus `json:"status,omitempty"`
}

// SigningCertificateDefinitionSpec defines the desired state of a signing certificate definition.
type SigningCertificateDefinitionSpec struct {
	// secret is the required reference to the Secret containing the signing certificate.
	// Both its name and namespace are required.
	// +required
	Secret *SecretReference `json:"secret,omitempty"`

	// issuer references the SigningCertificateDefinition whose live signing
	// certificate is expected to issue this signer's certificate.
	// It is optional; when omitted, this signer's certificate is expected to be
	// self-signed, rooting a certificate chain.
	// When present, this signer is an intermediate whose certificate is
	// expected to be issued by the referenced definition's live material.
	// Observed issuance is recorded on SigningCertificate.spec.issuer;
	// controllers verify it matches this declared issuer before regenerating.
	// Rotation orchestrators use these declared edges to resolve rotation
	// scopes, stage rotation fan-out, and detect issuer cycles.
	// +optional
	Issuer *SigningCertificateDefinitionReference `json:"issuer,omitempty"`
}

// SigningCertificateDefinitionStatus defines the observed state of a signing certificate definition.
// +kubebuilder:validation:MinProperties=0
type SigningCertificateDefinitionStatus struct {
	// conditions describe the current state of the signing certificate definition.
	// It is optional and, when omitted, no conditions have been reported.
	// Each condition type may appear at most once.
	// When specified, must set at least 1 condition and must not exceed 8 conditions.
	// +listType=map
	// +listMapKey=type
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// nextSigningCertificateOrdinal is the ordinal to use for the next signing certificate.
	// It is optional and defaults to zero when omitted.
	// When specified, must be at least 1.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self >= oldSelf",message="nextSigningCertificateOrdinal must only increase"
	NextSigningCertificateOrdinal int64 `json:"nextSigningCertificateOrdinal,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// SigningCertDefinitionList is a collection of signing certificate definitions.
//
// Compatibility level 1: Stable within a major release for a minimum of 12 months or 3 minor releases (whichever is longer).
// +openshift:compatibility-gen:level=1
type SigningCertificateDefinitionList struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is the standard list's metadata.
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`

	// items contains the signing certificate definitions in the list.
	// +required
	Items []SigningCertificateDefinition `json:"items"`
}
