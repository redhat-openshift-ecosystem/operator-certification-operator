package webhook

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/redhat-openshift-ecosystem/operator-certification-operator/internal/admissionpolicy"
)

const (
	podNamespace   = "openshift-operators"
	controllerUser = "system:serviceaccount:openshift-operators:certification-operator-controller-manager"
	adminGroup     = "system:cluster-admins"
)

// authorizer answers SubjectAccessReviews the way RBAC would for this test:
// members of adminGroup (or user "kube:admin") hold everything; user
// "crb-only" may create ClusterRoleBindings but not bind cluster-admin.
func authorizer(sarErr error) interceptor.Funcs {
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			sar, ok := obj.(*authorizationv1.SubjectAccessReview)
			if !ok {
				return c.Create(ctx, obj, opts...)
			}
			if sarErr != nil {
				return sarErr
			}
			s := sar.Spec
			switch {
			case slices.Contains(s.Groups, adminGroup), s.User == "kube:admin":
				sar.Status.Allowed = true
			case s.User == "crb-only":
				sar.Status.Allowed = s.ResourceAttributes.Resource == "clusterrolebindings"
			}
			return nil
		},
	}
}

func newValidator(t *testing.T, sarErr error, objs ...client.Object) *OperatorPipelineValidator {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithInterceptorFuncs(authorizer(sarErr)).Build()
	return &OperatorPipelineValidator{Client: cl, PodNamespace: podNamespace, Log: logr.Discard()}
}

func request(op admissionv1.Operation, user string, groups []string, newObj, oldObj string) admission.Request {
	req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: op,
		Namespace: "oco",
		Name:      "pipeline",
		UserInfo:  authenticationv1.UserInfo{Username: user, Groups: groups},
	}}
	if newObj != "" {
		req.Object = runtime.RawExtension{Raw: []byte(newObj)}
	}
	if oldObj != "" {
		req.OldObject = runtime.RawExtension{Raw: []byte(oldObj)}
	}
	return req
}

const (
	specA      = `{"spec":{"applyCIPipeline":true,"applyHostedPipeline":false,"applyReleasePipeline":false}}`
	specB      = `{"spec":{"applyCIPipeline":false,"applyHostedPipeline":false,"applyReleasePipeline":false}}`
	specAFinal = `{"metadata":{"finalizers":["certification.redhat.com/finalizer"]},"spec":{"applyCIPipeline":true,"applyHostedPipeline":false,"applyReleasePipeline":false}}`
	noSpec     = `{"metadata":{"name":"pipeline"}}`
	noSpecFin  = `{"metadata":{"name":"pipeline","finalizers":["certification.redhat.com/finalizer"]}}`
	emptyField = `{"spec":{"dockerRegistrySecretName":"","applyCIPipeline":true,"applyHostedPipeline":false,"applyReleasePipeline":false}}`
	droppedFld = `{"spec":{"applyCIPipeline":true,"applyHostedPipeline":false,"applyReleasePipeline":false}}`
)

func TestHandle(t *testing.T) {
	now := metav1.Now()
	terminating := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "oco", DeletionTimestamp: &now, Finalizers: []string{"kubernetes"}}}
	active := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "oco"}}

	tests := []struct {
		name    string
		req     admission.Request
		objs    []client.Object
		sarErr  error
		allowed bool
		code    int32
	}{
		{name: "admin via group creates", req: request(admissionv1.Create, "alice", []string{adminGroup}, specA, ""), allowed: true},
		{name: "admin via user creates", req: request(admissionv1.Create, "kube:admin", nil, specA, ""), allowed: true},
		{name: "admin updates spec", req: request(admissionv1.Update, "alice", []string{adminGroup}, specB, specA), allowed: true},
		{name: "admin deletes", req: request(admissionv1.Delete, "alice", []string{adminGroup}, "", specA), allowed: true},
		{name: "namespace editor creates", req: request(admissionv1.Create, "dr evil", []string{"system:authenticated"}, specA, "")},
		{name: "namespace editor updates", req: request(admissionv1.Update, "dr evil", nil, specB, specA)},
		{name: "namespace editor metadata-only update", req: request(admissionv1.Update, "dr evil", nil, specAFinal, specA)},
		{name: "namespace editor deletes", req: request(admissionv1.Delete, "dr evil", nil, "", specA)},
		{name: "can create CRBs but not bind cluster-admin", req: request(admissionv1.Create, "crb-only", nil, specA, "")},
		{name: "controller adds finalizer", req: request(admissionv1.Update, controllerUser, nil, specAFinal, specA), allowed: true},
		{name: "controller update, spec absent in both", req: request(admissionv1.Update, controllerUser, nil, noSpecFin, noSpec), allowed: true},
		{name: "controller update keeps empty field", req: request(admissionv1.Update, controllerUser, nil, emptyField, emptyField), allowed: true},
		{name: "controller changes spec", req: request(admissionv1.Update, controllerUser, nil, specB, specA)},
		{name: "controller drops an empty field", req: request(admissionv1.Update, controllerUser, nil, droppedFld, emptyField)},
		{name: "controller adds a spec", req: request(admissionv1.Update, controllerUser, nil, specA, noSpec)},
		{name: "controller removes the spec", req: request(admissionv1.Update, controllerUser, nil, noSpec, specA)},
		{name: "controller creates", req: request(admissionv1.Create, controllerUser, nil, specA, "")},
		{name: "controller deletes", req: request(admissionv1.Delete, controllerUser, nil, "", specA)},
		{name: "controller SA from another namespace", req: request(admissionv1.Update, "system:serviceaccount:evil:certification-operator-controller-manager", nil, specAFinal, specA)},
		{name: "namespace controller deletes in terminating namespace", req: request(admissionv1.Delete, admissionpolicy.NamespaceControllerUser, nil, "", specA), objs: []client.Object{terminating}, allowed: true},
		{name: "namespace controller deletes in active namespace", req: request(admissionv1.Delete, admissionpolicy.NamespaceControllerUser, nil, "", specA), objs: []client.Object{active}},
		{name: "namespace controller deletes, namespace missing", req: request(admissionv1.Delete, admissionpolicy.NamespaceControllerUser, nil, "", specA)},
		{name: "namespace controller creates", req: request(admissionv1.Create, admissionpolicy.NamespaceControllerUser, nil, specA, ""), objs: []client.Object{terminating}},
		{name: "connect is not checked", req: request(admissionv1.Connect, "dr evil", nil, "", ""), allowed: true},
		{name: "SAR failure is an error", req: request(admissionv1.Create, "dr evil", nil, specA, ""), sarErr: errors.New("apiserver unavailable"), code: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := newValidator(t, tt.sarErr, tt.objs...).Handle(context.Background(), tt.req)
			if resp.Allowed != tt.allowed {
				t.Fatalf("allowed = %v, want %v (result: %+v)", resp.Allowed, tt.allowed, resp.Result)
			}
			if tt.code != 0 {
				if resp.Result == nil || resp.Result.Code != tt.code {
					t.Fatalf("code = %+v, want %d", resp.Result, tt.code)
				}
				return
			}
			if !resp.Allowed && (resp.Result == nil || resp.Result.Message != admissionpolicy.DenialMessage) {
				t.Fatalf("denial message = %+v, want %q", resp.Result, admissionpolicy.DenialMessage)
			}
		})
	}
}

func TestSARCarriesRequesterIdentity(t *testing.T) {
	var got []authorizationv1.SubjectAccessReviewSpec
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	cl := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			sar := obj.(*authorizationv1.SubjectAccessReview)
			got = append(got, sar.Spec)
			sar.Status.Allowed = true
			return nil
		},
	}).Build()
	v := &OperatorPipelineValidator{Client: cl, PodNamespace: podNamespace, Log: logr.Discard()}
	req := request(admissionv1.Create, "alice", []string{"team-a", adminGroup}, specA, "")
	req.UserInfo.UID = "uid-1"
	req.UserInfo.Extra = map[string]authenticationv1.ExtraValue{"scopes.authorization.openshift.io": {"user:full"}}

	if resp := v.Handle(context.Background(), req); !resp.Allowed {
		t.Fatalf("expected allowed, got %+v", resp.Result)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 SubjectAccessReviews, got %d", len(got))
	}
	for _, spec := range got {
		if spec.User != "alice" || spec.UID != "uid-1" || !slices.Equal(spec.Groups, []string{"team-a", adminGroup}) ||
			!slices.Equal(spec.Extra["scopes.authorization.openshift.io"], []string{"user:full"}) {
			t.Fatalf("SAR did not carry requester identity: %+v", spec)
		}
	}
	if a := got[0].ResourceAttributes; a.Resource != "clusterrolebindings" || a.Verb != "create" || a.Group != "rbac.authorization.k8s.io" {
		t.Fatalf("first SAR = %+v", a)
	}
	if a := got[1].ResourceAttributes; a.Resource != "clusterroles" || a.Name != "cluster-admin" || a.Verb != "bind" {
		t.Fatalf("second SAR = %+v", a)
	}
}
