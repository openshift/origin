package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=cabundledefinitions,scope=Cluster
// +kubebuilder:subresource:status
// +openshift:api-approved.openshift.io=https://github.com/openshift/api/pull/3233
// +openshift:file-pattern=cvoRunLevel=0000_10,operatorName=pki-operator,operatorOrdering=01
// +openshift:enable:FeatureGate=ClusterWideCertRotation
// +openshift:compatibility-gen:level=1

// CABundleDefinition defines a certificate authority bundle assembled from signing certificate
// definitions and other certificate authority bundle definitions.
// Controllers resolve these references transitively and snapshot the resulting SigningCert
// references into a CABundle.
//
// Compatibility level 1: Stable within a major release for a minimum of 12 months or 3 minor releases (whichever is longer).
type CABundleDefinition struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is the standard object's metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the required desired configuration of the certificate authority bundle definition.
	// +required
	Spec *CABundleDefinitionSpec `json:"spec,omitempty"`

	// status is the observed state of the certificate authority bundle definition.
	// It is optional and, when omitted, no state has been observed yet.
	// +optional
	Status *CABundleDefinitionStatus `json:"status,omitempty"`
}

// CABundleDefinitionSpec defines the desired state of a certificate authority bundle definition.
type CABundleDefinitionSpec struct {
	// configMap identifies the canonical backing ConfigMap holding the PEM-encoded CA certificate bundle.
	// This field is required.
	// +required
	ConfigMap *ConfigMapReference `json:"configMap,omitempty"`

	// sources explicitly declares the upstream trust inputs coalesced into
	// spec.configMap: SigningCertificateDefinition resources, nested CABundleDefinition
	// resources, and raw ConfigMaps holding unmanaged user-supplied CAs.
	// Entries are replaced as a whole (the list is atomic; the canonical
	// bundle digest is computed independently of entry order).
	// When set, must have at least 1 entry and must not exceed 32 entries.
	// This field is required.
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +required
	Sources []CABundleDefinitionSource `json:"sources,omitempty"`
}

// CABundleDefinitionSource is a discriminated union declaring one upstream trust input
// coalesced into the CABundle's backing ConfigMap.
// Each member is required when the discriminator type selects it, and
// forbidden otherwise.
//
// +kubebuilder:validation:XValidation:rule="has(self.type) && self.type == 'SigningCertificateDefinition' ? has(self.signingCertificateDefinition) : !has(self.signingCertificateDefinition)",message="signingCertificateDefinition is required when type is SigningCertificateDefinition, and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="has(self.type) && self.type == 'CABundleDefinition' ? has(self.caBundleDefinition) : !has(self.caBundleDefinition)",message="caBundleDefinition is required when type is CABundleDefinition, and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="has(self.type) && self.type == 'ConfigMap' ? has(self.configMap) : !has(self.configMap)",message="configMap is required when type is ConfigMap, and forbidden otherwise"
// +union
type CABundleDefinitionSource struct {
	// type selects which upstream source kind this entry declares, and with
	// it which member of this union must carry the reference.
	// Valid values are "SigningCertificateDefinition", "CABundleDefinition" and "ConfigMap".
	// When set to "SigningCertificateDefinition", the live certificate of the
	// SigningCertificateDefinition named by the signingCertificateDefinition member is coalesced
	// into the bundle.
	// When set to "CABundleDefinition", the contents of the nested CABundleDefinition named by
	// the caBundleDefinition member are coalesced into the bundle, enabling aggregator
	// chains.
	// When set to "ConfigMap", the unmanaged, user-supplied CA material in
	// the raw ConfigMap named by the configMap member (for example
	// user-ca-bundle) is coalesced into the bundle.
	// This field is required.
	// +required
	// +unionDiscriminator
	Type CABundleDefinitionSourceType `json:"type,omitempty"`

	// signingCertificateDefinition references the upstream SigningCertificateDefinition whose
	// certificate is coalesced into this bundle.
	// Required when type is "SigningCertificateDefinition", and forbidden otherwise.
	// +optional
	// +unionMember
	SigningCertificateDefinition *SigningCertificateDefinitionReference `json:"signingCertificateDefinition,omitempty"`

	// caBundleDefinition references a nested, aggregated CABundleDefinition whose contents are
	// coalesced into this bundle.
	// Required when type is "CABundleDefinition", and forbidden otherwise.
	// +optional
	// +unionMember
	CABundleDefinition *CABundleDefinitionReference `json:"caBundleDefinition,omitempty"`

	// configMap references a raw ConfigMap holding unmanaged, user-supplied
	// CA material that is coalesced into this bundle.
	// Required when type is "ConfigMap", and forbidden otherwise.
	// +optional
	// +unionMember
	ConfigMap *ConfigMapReference `json:"configMap,omitempty"`
}

// CABundleDefinitionSourceType declares the kind of upstream trust input a CABundle
// source entry references.
// Valid values are "SigningCertificateDefinition", "CABundleDefinition" and "ConfigMap".
//
// +kubebuilder:validation:Enum=SigningCertificateDefinition;CABundleDefinition;ConfigMap
type CABundleDefinitionSourceType string

const (
	// CABundleDefinitionSourceTypeSigningCertificateDefinition coalesces the live certificate of
	// a SigningCertificateDefinition resource into the bundle.
	CABundleDefinitionSourceTypeSigningCertificateDefinition CABundleDefinitionSourceType = "SigningCertificateDefinition"

	// CABundleDefinitionSourceTypeCABundleDefinition coalesces the contents of a nested,
	// aggregated CABundleDefinition resource into the bundle.
	CABundleDefinitionSourceTypeCABundleDefinition CABundleDefinitionSourceType = "CABundleDefinition"

	// CABundleDefinitionSourceTypeConfigMap coalesces unmanaged, user-supplied CA
	// material from a raw ConfigMap into the bundle.
	CABundleDefinitionSourceTypeConfigMap CABundleDefinitionSourceType = "ConfigMap"
)

// CABundleDefinitionStatus defines the observed state of a certificate authority bundle definition.
// +kubebuilder:validation:MinProperties=0
type CABundleDefinitionStatus struct {
	// conditions describe the current state of the certificate authority bundle definition.
	// It is optional and, when omitted, no conditions have been reported.
	// Each condition type may appear at most once.
	// When specified, must set at least 1 condition and must not exceed 8 conditions.
	// +listType=map
	// +listMapKey=type
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// nextCABundleOrdinal is the ordinal to use for the next certificate authority bundle.
	// It is optional and defaults to zero when omitted.
	// When specified, must be at least 1.
	// Must only increase in value.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self >= oldSelf",message="nextCABundleOrdinal must only increase"
	NextCABundleOrdinal int64 `json:"nextCABundleOrdinal,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// CABundleDefinitionList is a collection of certificate authority bundle definitions.
//
// Compatibility level 1: Stable within a major release for a minimum of 12 months or 3 minor releases (whichever is longer).
// +openshift:compatibility-gen:level=1
type CABundleDefinitionList struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is the standard list's metadata.
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`

	// items contains the certificate authority bundle definitions in the list.
	// +required
	Items []CABundleDefinition `json:"items"`
}
