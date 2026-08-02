package builtin

import (
	"context"
	"fmt"
	"maps"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// InstantiateAnnotation marks jobs created by hand from a CronJob, as
// kubectl create job --from=cronjob/x does.
const InstantiateAnnotation = "cronjob.kubernetes.io/instantiate"

// maxJobName keeps "<cronjob>-manual-xxxxx" a valid label value (63).
const maxJobName = 63

// triggerAction creates a Job from a CronJob's job template now.
type triggerAction struct{ env *env }

func (a *triggerAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{ID: IDTriggerCron, Title: "Trigger now", Key: "t", Writes: true})
}

func (a *triggerAction) Applies(k resource.Kind) bool {
	return is(k, resource.CronJobs) && k.Can("get")
}

func (a *triggerAction) cronJob(ctx context.Context, t action.Target) (*batchv1.CronJob, error) {
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return nil, err
	}
	r := t.Refs[0]
	rctx, cancel := withTimeout(ctx)
	defer cancel()
	cj, err := sess.Clientset().BatchV1().CronJobs(r.Namespace).Get(rctx, r.Name, metav1.GetOptions{})
	if err != nil {
		return nil, friendly(err, op{verb: "get", resource: "cronjobs", namespace: r.Namespace, name: r.Name})
	}
	return cj, nil
}

func (a *triggerAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	cj, err := a.cronJob(ctx, t)
	if err != nil {
		return action.Preview{}, err
	}
	s := fmt.Sprintf("Create job %s/%s-manual-<random> from cronjob %s now (context %s), outside its schedule %q.",
		cj.Namespace, jobPrefix(cj.Name), cj.Name, t.Context, cj.Spec.Schedule)
	if cj.Spec.Suspend != nil && *cj.Spec.Suspend {
		s += "\nNote: the cronjob is suspended; the job runs anyway."
	}
	return action.Preview{Summary: s}, nil
}

func (a *triggerAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	cj, err := a.cronJob(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	suffix, err := a.env.randString(5)
	if err != nil {
		return action.Result{}, err
	}
	job := jobFromCronJob(cj, jobPrefix(cj.Name)+"-manual-"+suffix)
	rctx, cancel := withTimeout(ctx)
	defer cancel()
	created, err := sess.Clientset().BatchV1().Jobs(cj.Namespace).Create(rctx, job, metav1.CreateOptions{FieldManager: FieldManager})
	if err != nil {
		return action.Result{}, friendly(err, op{verb: "create", resource: "jobs", namespace: cj.Namespace})
	}
	return action.Result{Message: fmt.Sprintf("Created job %s/%s from cronjob %s", created.Namespace, created.Name, cj.Name)}, nil
}

// jobPrefix truncates a cronjob name so that the job name stays valid.
func jobPrefix(name string) string {
	const suffixLen = len("-manual-") + 5
	if len(name)+suffixLen > maxJobName {
		return name[:maxJobName-suffixLen]
	}
	return name
}

// jobFromCronJob builds the job kubectl create job --from=cronjob/<name>
// would: the job template's labels, annotations and spec, the
// "instantiate: manual" annotation and a controller owner reference.
func jobFromCronJob(cj *batchv1.CronJob, name string) *batchv1.Job {
	ann := map[string]string{InstantiateAnnotation: "manual"}
	maps.Copy(ann, cj.Spec.JobTemplate.Annotations)
	ann[InstantiateAnnotation] = "manual"
	return &batchv1.Job{
		TypeMeta: metav1.TypeMeta{APIVersion: batchv1.SchemeGroupVersion.String(), Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       cj.Namespace,
			Annotations:     ann,
			Labels:          maps.Clone(cj.Spec.JobTemplate.Labels),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cj, batchv1.SchemeGroupVersion.WithKind("CronJob"))},
		},
		Spec: *cj.Spec.JobTemplate.Spec.DeepCopy(),
	}
}
