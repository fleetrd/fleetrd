// Package v1alpha1 holds fleetrd's Kubernetes API. The CRD types aren't
// written yet; for now it defines the API group and version.
package v1alpha1

// Domain is the DNS domain fleetrd's API groups live under. This
// is the only place the domain appears in code.
const Domain = "fleetrd.com"

// Version is the API version of every fleetrd kind until v1.0.
const Version = "v1alpha1"

// Group is the API group of fleetrd's own kinds, such as Stack and Plan.
// Typed resources from providers use subgroups such as s3.aws.fleetrd.com.
const Group = Domain
