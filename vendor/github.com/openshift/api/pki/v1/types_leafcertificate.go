package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=leafcertificates,scope=Cluster
// +kubebuilder:subresource:status
// +openshift:api-approved.openshift.io=https://github.com/openshift/api/pull/3233
// +openshift:file-pattern=cvoRunLevel=0000_10,operatorName=pki-operator,operatorOrdering=01
// +openshift:enable:FeatureGate=ClusterWideCertRotation
// +openshift:compatibility-gen:level=1

// LeafCertificate represents an instance of a leaf certificate.
//
// Compatibility level 1: Stable within a major release for a minimum of 12 months or 3 minor releases (whichever is longer).
type LeafCertificate struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is the standard object's metadata.
	// the name will always be LeafCertificateDefinition.name-<.status.nextOrdinal
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the required observed configuration of the certificate.
	// spec is immutable.
	// +required
	// +immutable
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
	Spec *LeafCertificateSpec `json:"spec,omitempty"`

	// status is the observed state of the certificate.
	// It is optional and, when omitted, no state has been observed yet.
	// +optional
	Status *LeafCertificateStatus `json:"status,omitempty"`
}

// LeafCertificateSpec defines the observed state of a certificate.
type LeafCertificateSpec struct {
	// leafCertificateDefinition is the required reference to the LeafCertificateDefinition
	// that defines this leaf certificate in the cluster.
	// +required
	LeafCertificateDefinition *LeafCertificateDefinitionReference `json:"leafCertificateDefinition,omitempty"`

	// algorithm specifies the observed algorithm for the certificate.
	// It is optional. When omitted, no algorithm is specified.
	// When set, must not be empty and must not exceed 256 characters in length.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Algorithm string `json:"algorithm,omitempty"`

	// thumbprint is the lowercase hexadecimal SHA-256 digest of the DER-encoded certificate.
	// Must be exactly 64 characters drawn from 0-9 and a-f.
	// thumbprint is required.
	// +required
	Thumbprint SHA256Digest `json:"thumbprint,omitempty"`
}

// IssuerThumbprint is a representation of a signing certificate thumbprint
// with an optional reference linking the thumbprint to an observed instance
// of a SigningCertificate.
type IssuerThumbprint struct {
	// signingCertificate is a reference to the SigningCertificate that issued the certificate.
	// signingCertificate is optional.
	// When omitted, there is not yet a SigningCertificate associated with the thumbprint.
	// +optional
	SigningCertificate *SigningCertificateReference `json:"signingCertificate,omitempty"`

	// thumbprint is the lowercase hexadecimal SHA-256 digest of the DER-encoded signing certificate.
	// Must be exactly 64 characters drawn from 0-9 and a-f.
	// thumbprint is required.
	// +required
	Thumbprint SHA256Digest `json:"thumbprint,omitempty"`
}

// LeafCertificateStatus defines the observed state of a certificate.
// +kubebuilder:validation:MinProperties=0
type LeafCertificateStatus struct {
	// conditions describe the current state of the certificate.
	// It is optional and, when omitted, no conditions have been reported.
	// Each condition type may appear at most once.
	// When specified, must set at least 1 condition and must not exceed 8 conditions.
	// +listType=map
	// +listMapKey=type
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// issuer is the verified issuer of this leaf certificate.
	// issuer is optional.
	// +optional
	Issuer *IssuerThumbprint `json:"issuer,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// LeafCertificateList is a collection of leaf certificates.
//
// Compatibility level 1: Stable within a major release for a minimum of 12 months or 3 minor releases (whichever is longer).
// +openshift:compatibility-gen:level=1
type LeafCertificateList struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is the standard list's metadata.
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`

	// items contains the leaf certificates in the list.
	// +required
	Items []LeafCertificate `json:"items"`
}
