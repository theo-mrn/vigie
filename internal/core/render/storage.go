package render

import (
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/runtime"
	storageutil "k8s.io/kubectl/pkg/util/storage"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

const unset = "<unset>"

// --- PersistentVolumeClaims ----------------------------------------------

type pvcRenderer struct{}

// Columns implements Renderer.
func (pvcRenderer) Columns() []Column { return pvcColumns() }

func pvcColumns() []Column {
	return []Column{
		nameColumn(),
		column("status", "STATUS", 7, 0),
		column("volume", "VOLUME", 10, 2),
		numColumn("capacity", "CAPACITY", 8),
		column("access-modes", "ACCESS MODES", 12, 0),
		column("storageclass", "STORAGECLASS", 12, 1),
		column("volumeattributesclass", "VOLUMEATTRIBUTESCLASS", 21, 0),
		ageColumn(),
		wideColumn(column("volumemode", "VOLUMEMODE", 10, 0)),
	}
}

func pvcPhase(p *corev1.PersistentVolumeClaim) (string, Health) {
	if p.DeletionTimestamp != nil {
		return "Terminating", HealthWarn
	}
	switch p.Status.Phase {
	case corev1.ClaimBound:
		return string(p.Status.Phase), HealthOK
	case corev1.ClaimPending:
		return string(p.Status.Phase), HealthWarn
	case corev1.ClaimLost:
		return string(p.Status.Phase), HealthBad
	}
	return string(p.Status.Phase), HealthUnknown
}

// Row implements Renderer.
func (pvcRenderer) Row(obj runtime.Object, now time.Time) Row {
	p, ok := asTyped[corev1.PersistentVolumeClaim](obj)
	if !ok {
		return fallbackRow(obj, pvcColumns(), now)
	}
	phase, h := pvcPhase(p)
	capacity, accessModes := "", ""
	if p.Spec.VolumeName != "" {
		accessModes = storageutil.GetAccessModesAsString(p.Status.AccessModes)
		q := p.Status.Capacity[corev1.ResourceStorage]
		capacity = q.String()
	}
	vac := unset
	if v := strPtr(p.Spec.VolumeAttributesClassName); v != "" {
		vac = v
	}
	volumeMode := unset
	if p.Spec.VolumeMode != nil {
		volumeMode = string(*p.Spec.VolumeMode)
	}
	row := baseRow(&p.ObjectMeta, 9)
	row.Cells = append(row.Cells,
		Text(p.Name),
		Cell{Text: phase, Health: h},
		Text(p.Spec.VolumeName),
		Text(capacity),
		Text(accessModes),
		Text(storageutil.GetPersistentVolumeClaimClass(p)),
		mutedIfUnset(vac),
		ageCell(row.Created, now),
		mutedIfUnset(volumeMode),
	)
	row.Health = h
	return row
}

func mutedIfUnset(s string) Cell {
	if s == unset {
		return Cell{Text: s, Attr: AttrMuted}
	}
	return Text(s)
}

// Details implements Renderer.
func (pvcRenderer) Details(obj runtime.Object) Details {
	p, ok := asTyped[corev1.PersistentVolumeClaim](obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(&p.ObjectMeta)...)
	var spec, status fields
	sc := storageutil.GetPersistentVolumeClaimClass(p)
	spec.addLink("Storage class", sc, ref(resource.StorageClasses.ID(), "", sc))
	spec.add("Access modes", storageutil.GetAccessModesAsString(p.Spec.AccessModes))
	if q, ok := p.Spec.Resources.Requests[corev1.ResourceStorage]; ok {
		spec.add("Requested", q.String())
	}
	if p.Spec.VolumeMode != nil {
		spec.add("Volume mode", string(*p.Spec.VolumeMode))
	}
	spec.add("Volume attributes class", strPtr(p.Spec.VolumeAttributesClassName))
	if ds := p.Spec.DataSource; ds != nil {
		spec.add("Data source", ds.Kind+"/"+ds.Name)
	}
	b.section("Spec", spec)
	phase, h := pvcPhase(p)
	status.addHealth("Status", phase, h)
	status.addLink("Volume", p.Spec.VolumeName, ref(resource.PersistentVolumes.ID(), "", p.Spec.VolumeName))
	if q, ok := p.Status.Capacity[corev1.ResourceStorage]; ok {
		status.add("Capacity", q.String())
	}
	status.add("Bound access modes", storageutil.GetAccessModesAsString(p.Status.AccessModes))
	b.section("Status", status)
	conds := make([]cond, 0, len(p.Status.Conditions))
	for _, c := range p.Status.Conditions {
		conds = append(conds, cond{string(c.Type), string(c.Status), c.Reason, c.Message})
	}
	b.add(conditionsSection(conds))
	return b.details()
}

// --- PersistentVolumes ----------------------------------------------------

type pvRenderer struct{}

// Columns implements Renderer.
func (pvRenderer) Columns() []Column { return pvColumns() }

func pvColumns() []Column {
	return []Column{
		nameColumn(),
		numColumn("capacity", "CAPACITY", 8),
		column("access-modes", "ACCESS MODES", 12, 0),
		column("reclaim-policy", "RECLAIM POLICY", 14, 0),
		column("status", "STATUS", 9, 0),
		column("claim", "CLAIM", 15, 2),
		column("storageclass", "STORAGECLASS", 12, 1),
		column("volumeattributesclass", "VOLUMEATTRIBUTESCLASS", 21, 0),
		column("reason", "REASON", 6, 1),
		ageColumn(),
		wideColumn(column("volumemode", "VOLUMEMODE", 10, 0)),
	}
}

func pvPhase(p *corev1.PersistentVolume) (string, Health) {
	if p.DeletionTimestamp != nil {
		return "Terminating", HealthWarn
	}
	switch p.Status.Phase {
	case corev1.VolumeBound, corev1.VolumeAvailable:
		return string(p.Status.Phase), HealthOK
	case corev1.VolumePending, corev1.VolumeReleased:
		return string(p.Status.Phase), HealthWarn
	case corev1.VolumeFailed:
		return string(p.Status.Phase), HealthBad
	}
	return string(p.Status.Phase), HealthUnknown
}

func pvClaim(p *corev1.PersistentVolume) string {
	if p.Spec.ClaimRef == nil {
		return ""
	}
	return p.Spec.ClaimRef.Namespace + "/" + p.Spec.ClaimRef.Name
}

// Row implements Renderer.
func (pvRenderer) Row(obj runtime.Object, now time.Time) Row {
	p, ok := asTyped[corev1.PersistentVolume](obj)
	if !ok {
		return fallbackRow(obj, pvColumns(), now)
	}
	phase, h := pvPhase(p)
	q := p.Spec.Capacity[corev1.ResourceStorage]
	vac := unset
	if v := strPtr(p.Spec.VolumeAttributesClassName); v != "" {
		vac = v
	}
	volumeMode := unset
	if p.Spec.VolumeMode != nil {
		volumeMode = string(*p.Spec.VolumeMode)
	}
	row := baseRow(&p.ObjectMeta, 11)
	row.Cells = append(row.Cells,
		Text(p.Name),
		Text(q.String()),
		Text(storageutil.GetAccessModesAsString(p.Spec.AccessModes)),
		Text(string(p.Spec.PersistentVolumeReclaimPolicy)),
		Cell{Text: phase, Health: h},
		Text(pvClaim(p)),
		Text(storageutil.GetPersistentVolumeClass(p)),
		mutedIfUnset(vac),
		Text(p.Status.Reason),
		ageCell(row.Created, now),
		mutedIfUnset(volumeMode),
	)
	row.Health = h
	return row
}

// Details implements Renderer.
func (pvRenderer) Details(obj runtime.Object) Details {
	p, ok := asTyped[corev1.PersistentVolume](obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(&p.ObjectMeta)...)
	var spec, status fields
	q := p.Spec.Capacity[corev1.ResourceStorage]
	spec.add("Capacity", q.String())
	spec.add("Access modes", storageutil.GetAccessModesAsString(p.Spec.AccessModes))
	spec.add("Reclaim policy", string(p.Spec.PersistentVolumeReclaimPolicy))
	sc := storageutil.GetPersistentVolumeClass(p)
	spec.addLink("Storage class", sc, ref(resource.StorageClasses.ID(), "", sc))
	if cr := p.Spec.ClaimRef; cr != nil {
		spec.addLink("Claim", pvClaim(p), ref(resource.PersistentVolumeClaims.ID(), cr.Namespace, cr.Name))
	}
	if p.Spec.VolumeMode != nil {
		spec.add("Volume mode", string(*p.Spec.VolumeMode))
	}
	if len(p.Spec.MountOptions) > 0 {
		spec.add("Mount options", strings.Join(p.Spec.MountOptions, ","))
	}
	src, h := pvSource(&p.Spec.PersistentVolumeSource)
	spec.addField(Field{Key: "Source", Value: src, Health: h, Attr: AttrCode})
	if p.Spec.NodeAffinity != nil && p.Spec.NodeAffinity.Required != nil {
		spec.add("Node affinity", "required ("+strconv.Itoa(len(p.Spec.NodeAffinity.Required.NodeSelectorTerms))+" term(s))")
	}
	b.section("Spec", spec)
	phase, ph := pvPhase(p)
	status.addHealth("Status", phase, ph)
	status.add("Reason", p.Status.Reason)
	status.add("Message", p.Status.Message)
	b.section("Status", status)
	return b.details()
}

func pvSource(s *corev1.PersistentVolumeSource) (string, Health) {
	switch {
	case s.CSI != nil:
		return "CSI " + s.CSI.Driver + " " + s.CSI.VolumeHandle, HealthUnknown
	case s.HostPath != nil:
		return "HostPath " + s.HostPath.Path, HealthWarn
	case s.Local != nil:
		return "Local " + s.Local.Path, HealthUnknown
	case s.NFS != nil:
		return "NFS " + s.NFS.Server + ":" + s.NFS.Path, HealthUnknown
	case s.ISCSI != nil:
		return "iSCSI " + s.ISCSI.TargetPortal, HealthUnknown
	case s.FC != nil:
		return "FC", HealthUnknown
	}
	return "Other", HealthUnknown
}

// --- StorageClasses ---------------------------------------------------------

type storageClassRenderer struct{}

// Columns implements Renderer.
func (storageClassRenderer) Columns() []Column { return storageClassColumns() }

func storageClassColumns() []Column {
	return []Column{
		nameColumn(),
		column("provisioner", "PROVISIONER", 12, 2),
		column("reclaimpolicy", "RECLAIMPOLICY", 13, 0),
		column("volumebindingmode", "VOLUMEBINDINGMODE", 17, 0),
		column("allowvolumeexpansion", "ALLOWVOLUMEEXPANSION", 20, 0),
		ageColumn(),
	}
}

func storageClassFields(sc *storagev1.StorageClass) (name, reclaim, binding string, expansion bool) {
	name = sc.Name
	if storageutil.IsDefaultAnnotationText(sc.ObjectMeta) == "Yes" {
		name += " (default)"
	}
	reclaim = string(corev1.PersistentVolumeReclaimDelete)
	if sc.ReclaimPolicy != nil {
		reclaim = string(*sc.ReclaimPolicy)
	}
	binding = string(storagev1.VolumeBindingImmediate)
	if sc.VolumeBindingMode != nil {
		binding = string(*sc.VolumeBindingMode)
	}
	expansion = sc.AllowVolumeExpansion != nil && *sc.AllowVolumeExpansion
	return name, reclaim, binding, expansion
}

// Row implements Renderer.
func (storageClassRenderer) Row(obj runtime.Object, now time.Time) Row {
	sc, ok := asTyped[storagev1.StorageClass](obj)
	if !ok {
		return fallbackRow(obj, storageClassColumns(), now)
	}
	name, reclaim, binding, expansion := storageClassFields(sc)
	row := baseRow(&sc.ObjectMeta, 6)
	nameCell := Text(name)
	if name != sc.Name {
		nameCell.Attr = AttrEmphasis
	}
	row.Cells = append(row.Cells,
		nameCell,
		codeCell(sc.Provisioner),
		Text(reclaim),
		Text(binding),
		Text(boolText(expansion)),
		ageCell(row.Created, now),
	)
	return row
}

// Details implements Renderer.
func (storageClassRenderer) Details(obj runtime.Object) Details {
	sc, ok := asTyped[storagev1.StorageClass](obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(&sc.ObjectMeta)...)
	_, reclaim, binding, expansion := storageClassFields(sc)
	var spec fields
	spec.add("Default", storageutil.IsDefaultAnnotationText(sc.ObjectMeta))
	spec.addAttr("Provisioner", sc.Provisioner, AttrCode)
	spec.add("Reclaim policy", reclaim)
	spec.add("Volume binding mode", binding)
	spec.add("Allow volume expansion", boolText(expansion))
	if len(sc.MountOptions) > 0 {
		spec.add("Mount options", strings.Join(sc.MountOptions, ","))
	}
	b.section("Spec", spec)
	b.add(mapSection("Parameters", sc.Parameters, nil))
	return b.details()
}
