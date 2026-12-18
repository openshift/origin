package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=leafcertificatedefinitions,scope=Cluster
// +kubebuilder:subresource:status
// +openshift:api-approved.openshift.io=https://github.com/openshift/api/pull/3233
// +openshift:file-pattern=cvoRunLevel=0000_10,operatorName=pki-operator,operatorOrdering=01
// +openshift:enable:FeatureGate=ClusterWideCertRotation
// +openshift:compatibility-gen:level=1

// LeafCertificateDefinition defines a leaf certificate, the secret for it to be written to,
// and the SigningCertificateDefinition that is expected to issue (sign) it.
//
// Compatibility level 1: Stable within a major release for a minimum of 12 months or 3 minor releases (whichever is longer).
type LeafCertificateDefinition struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is the standard object's metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the required desired configuration of the leaf certification definition
	// +required
	Spec *LeafCertificateDefinitionSpec `json:"spec,omitempty"`

	// status is the observed state of the leaf certificate definition.
	// It is optional and, when omitted, no state has been observed yet.
	// +optional
	Status *LeafCertificateDefinitionStatus `json:"status,omitempty"`
}

// LeafCertificateDefinitionSpec defines the desired state of a leaf certificate definition.
type LeafCertificateDefinitionSpec struct {
	// signingCertificateDefinition references the canonical SigningCertificateDefinition that
	// issues the desired leaf certificate.
	// This field is required.
	// +required
	SigningCertificateDefinition *SigningCertificateDefinitionReference `json:"signingCertificateDefinition,omitempty"`

	// secret identifies the canonical backing Secret holding this leaf certificate.
	// This field is required.
	// +required
	Secret *SecretReference `json:"secret,omitempty"`
}

// LeafCertificateDefinitionStatus defines the observed state of a leaf certificate definition.
// +kubebuilder:validation:MinProperties=0
type LeafCertificateDefinitionStatus struct {
	// conditions describe the current state of the leaf certificate definition.
	// It is optional and, when omitted, no conditions have been reported.
	// Each condition type may appear at most once.
	// When specified, must set at least 1 condition and must not exceed 8 conditions.
	// +listType=map
	// +listMapKey=type
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// nextLeafCertificateOrdinal is the ordinal to use for the next leaf certificate.
	// It is optional and defaults to zero when omitted.
	// When specified, must be at least 1.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self >= oldSelf",message="nextLeafCertificateOrdinal must only increase"
	NextLeafCertificateOrdinal int64 `json:"nextLeafCertificateOrdinal,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// LeafCertificateDefinitionList is a collection of leaf certificate definitions.
//
// Compatibility level 1: Stable within a major release for a minimum of 12 months or 3 minor releases (whichever is longer).
// +openshift:compatibility-gen:level=1
type LeafCertificateDefinitionList struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is the standard list's metadata.
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`

	// items contains the leaf certificate definitions in the list.
	// +required
	Items []LeafCertificateDefinition `json:"items"`
}
