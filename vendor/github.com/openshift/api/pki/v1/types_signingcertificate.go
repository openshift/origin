package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=signingcertificates,scope=Cluster
// +kubebuilder:subresource:status
// +openshift:api-approved.openshift.io=https://github.com/openshift/api/pull/3233
// +openshift:file-pattern=cvoRunLevel=0000_10,operatorName=pki-operator,operatorOrdering=01
// +openshift:enable:FeatureGate=ClusterWideCertRotation
// +openshift:compatibility-gen:level=1

// SigningCertificate represents a signing certificate, and the secret for it to be written to.
//
// Compatibility level 1: Stable within a major release for a minimum of 12 months or 3 minor releases (whichever is longer).
type SigningCertificate struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is the standard object's metadata.
	// the name will always be SigningCertificateDefinition.name-<SigningCertificateDefinition.status.nextSigningCertificateOrdinal>
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the required desired configuration of the signing certificate.
	// +required
	// +immutable
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
	Spec SigningCertificateSpec `json:"spec,omitzero"`

	// status is the observed state of the signing certificate.
	// It is optional and, when omitted, no state has been observed yet.
	// +optional
	Status *SigningCertificateStatus `json:"status,omitempty"`
}

// SigningCertificateSpec defines the desired state of a signing certificate.
type SigningCertificateSpec struct {
	// signingCertificateDefinition is the required reference to the SigningCertDefinition
	// that defines this signing certificate in the cluster.
	// +required
	SigningCertificateDefinition SigningCertificateDefinitionReference `json:"signingCertificateDefinition,omitzero"`

	// algorithm specifies the desired algorithm for the signing certificate.
	// It is optional. When omitted, no algorithm is specified.
	// When set, must not be empty and must not exceed 256 characters in length.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Algorithm string `json:"algorithm,omitempty"`

	// thumbprint is the lowercase hexadecimal SHA-256 digest of the DER-encoded certificate.
	// Must be exactly 64 characters drawn from 0-9 and a-f.
	// When omitted, there is no certificate in the backing Secret.
	// +kubebuilder:validation:MinLength=64
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="self.matches('^[0-9a-f]{64}$')",message="must be a lowercase hexadecimal SHA-256 digest: exactly 64 characters drawn from 0-9 and a-f"
	// +optional
	Thumbprint string `json:"thumbprint,omitempty"`

	// issuer is reference to the signing certificate that issued this signing certificate.
	// issuer is optional.
	// When omitted, this signing certificate is a self-signed signing certificate.
	// When present, this signing certificate is an intermediate signing certificate.
	// +optional
	Issuer IssuerThumbprint `json:"issuer,omitzero"`
}

// SigningCertStatus defines the observed state of a signing certificate.
// +kubebuilder:validation:MinProperties=0
type SigningCertificateStatus struct {
	// conditions describe the current state of the signing certificate.
	// It is optional and, when omitted, no conditions have been reported.
	// Each condition type may appear at most once.
	// When specified, must set at least 1 condition and must not exceed 8 conditions.
	// +listType=map
	// +listMapKey=type
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// SigningCertificateList is a collection of signing certificates.
//
// Compatibility level 1: Stable within a major release for a minimum of 12 months or 3 minor releases (whichever is longer).
// +openshift:compatibility-gen:level=1
type SigningCertificateList struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is the standard list's metadata.
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`

	// items contains the signing certificates in the list.
	// +required
	Items []SigningCertificate `json:"items"`
}
