package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=cabundles,scope=Cluster
// +kubebuilder:subresource:status
// +openshift:api-approved.openshift.io=https://github.com/openshift/api/pull/3233
// +openshift:file-pattern=cvoRunLevel=0000_10,operatorName=pki-operator,operatorOrdering=01
// +openshift:enable:FeatureGate=ClusterWideCertRotation
// +openshift:compatibility-gen:level=1

// CABundle represents a snapshot of signing certificate references resolved from a CABundleDefinition.
// Its references identify concrete SigningCertificate objects, including those resolved transitively
// through other CABundleDefinitions. It can also include user-defined CA certificates from ConfigMaps.
//
// Compatibility level 1: Stable within a major release for a minimum of 12 months or 3 minor releases (whichever is longer).
type CABundle struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is the standard object's metadata.
	// the name will always be CABundleDefinition.name-<.status.nextOrdinal>
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the required observed configuration of the certificate authority bundle.
	// spec is immutable.
	// +required
	// +immutable
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
	Spec *CABundleSpec `json:"spec,omitempty"`

	// status is the observed state of the certificate authority bundle.
	// It is optional and, when omitted, no state has been observed yet.
	// +optional
	Status *CABundleStatus `json:"status,omitempty"`
}

// CABundleSpec defines the observed state of a certificate authority bundle.
type CABundleSpec struct {
	// caBundleDefinition is the required reference to the CABundleDefinition
	// that defines this ca bundle in the cluster.
	// +required
	CABundleDefinition *CABundleDefinitionReference `json:"caBundleDefinition,omitempty"`
	
	// certificateThumbprints is the set of thumbprints and, optionally,
	// their source that are present within this CA bundle.
	// When set, must have at least 1 entry and must not exceed 64 entries.
	// certificateThumbprints is optional.
	// When omitted, there are not certificates in the bundle.
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +optional
	CertificateThumbprints []SHA256Digest `json:"certificateThumbprints,omitempty"`

	// thumbprint is the canonical lowercase hexadecimal SHA-256 digest of
	// the bundle: the individual lowercase hexadecimal SHA-256 DER
	// certificate thumbprints are deduplicated, sorted lexicographically,
	// joined with "\n", and hashed again. This makes the digest insensitive
	// to certificate order and duplicates within the bundle.
	// Must be exactly 64 characters drawn from 0-9 and a-f.
	// When omitted, the CABundle has no thumbprint (i.e no contents).
	// +optional
	Thumbprint SHA256Digest `json:"thumbprint,omitempty"`
}

type CABundleCertificateThumbprint struct {
	// references is a list of references to the canonical sources of this certificate.
	// references is required.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +required
	References []CABundleCertificateSource `json:"references,omitempty"`

	// thumbprint is the lowercase hexadecimal SHA-256 digest of the DER-encoded certificate.
	// Must be exactly 64 characters drawn from 0-9 and a-f.
	// thumbprint is required.
	// +required
	Thumbprint SHA256Digest `json:"thumbprint,omitempty"`
}

// CABundleCertificateSource is a discriminated union declaring one upstream trust input
// coalesced into the CABundle's backing ConfigMap.
// Each member is required when the discriminator type selects it, and
// forbidden otherwise.
//
// +kubebuilder:validation:XValidation:rule="has(self.type) && self.type == 'SigningCertificate' ? has(self.signingCertificate) : !has(self.signingCertificate)",message="signingCertificate is required when type is SigningCertificate, and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="has(self.type) && self.type == 'CABundle' ? has(self.caBundle) : !has(self.caBundle)",message="caBundle is required when type is CABundle, and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="has(self.type) && self.type == 'ConfigMap' ? has(self.configMap) : !has(self.configMap)",message="configMap is required when type is ConfigMap, and forbidden otherwise"
// +union
type CABundleCertificateSource struct {
	// type selects which upstream source kind this entry declares, and with
	// it which member of this union must carry the reference.
	// Valid values are "SigningCertificate", "CABundle" and "ConfigMap".
	// When set to "SigningCertificate", the snapshot of the
	// SigningCertificate named by the signingCertificate member is included
	// into the bundle.
	// When set to "CABundle", the contents of the nested CABundle named by
	// the caBundle member are coalesced into the bundle, enabling aggregator
	// chains.
	// When set to "ConfigMap", the unmanaged, user-supplied CA material in
	// the raw ConfigMap named by the configMap member (for example
	// user-ca-bundle) is coalesced into the bundle.
	// This field is required.
	// +required
	// +unionDiscriminator
	Type CABundleSourceType `json:"type,omitempty"`

	// signingCertificate references the upstream SigningCertificate whose
	// live certificate is coalesced into this bundle.
	// Required when type is "SigningCertificate", and forbidden otherwise.
	// +optional
	// +unionMember
	SigningCertificate *SigningCertificateReference `json:"signingCertificate,omitempty"`

	// caBundle references a nested, aggregated CABundle whose contents are
	// coalesced into this bundle.
	// Required when type is "CABundle", and forbidden otherwise.
	// +optional
	// +unionMember
	CABundle *CABundleReference `json:"caBundle,omitempty"`

	// configMap references a raw ConfigMap holding unmanaged, user-supplied
	// CA material that is coalesced into this bundle.
	// Required when type is "ConfigMap", and forbidden otherwise.
	// +optional
	// +unionMember
	ConfigMap *ConfigMapReference `json:"configMap,omitempty"`
}

// CABundleSourceType declares the kind of upstream trust input a CABundle
// source entry references.
// Valid values are "SigningCertificate", "CABundle" and "ConfigMap".
//
// +kubebuilder:validation:Enum=SigningCertificate;CABundle;ConfigMap
type CABundleSourceType string

const (
	// CABundleSourceTypeSigningCertificate coalesces the certificate of
	// a SigningCertificate resource into the bundle.
	CABundleSourceTypeSigningCertificate CABundleSourceType = "SigningCertificate"

	// CABundleSourceTypeCABundle coalesces the contents of a nested,
	// aggregated CABundle resource into the bundle.
	CABundleSourceTypeCABundle CABundleSourceType = "CABundle"

	// CABundleSourceTypeConfigMap coalesces unmanaged, user-supplied CA
	// material from a raw ConfigMap into the bundle.
	CABundleSourceTypeConfigMap CABundleSourceType = "ConfigMap"
)

// CABundleStatus defines the observed state of a certificate authority bundle.
// +kubebuilder:validation:MinProperties=0
type CABundleStatus struct {
	// conditions describe the current state of the certificate authority bundle.
	// It is optional and, when omitted, no conditions have been reported.
	// Each condition type may appear at most once.
	// When specified, must set at least 1 condition and must not exceed 8 conditions.
	// +listType=map
	// +listMapKey=type
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// sources is a mapping of certificateThumbprints to their canonical sources.
	// sources is optional.
	// When omitted, we have not mapped any certificateThumbprints to their
	// canonical source. When a certificateThumbprints entry is missing from
	// this list, that particular thumbprint does not yet have any identified
	// canonical sources.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=thumbprint
	Sources []CABundleCertificateThumbprint `json:"sources,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// CABundleList is a collection of certificate authority bundles.
//
// Compatibility level 1: Stable within a major release for a minimum of 12 months or 3 minor releases (whichever is longer).
// +openshift:compatibility-gen:level=1
type CABundleList struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is the standard list's metadata.
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`

	// items contains the certificate authority bundles in the list.
	// +required
	Items []CABundle `json:"items"`
}
