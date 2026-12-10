package server

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const modelConnectionMetadataName = "agentteams-model-connection-metadata"
const modelConnectionDescriptionsKey = "descriptions.json"

// Reserve space for derived route and service-source names.
var newModelConnectionID = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,38}[a-z0-9])?$`)

func popModelDescription(provider map[string]any) (*string, error) {
	value, exists := provider["description"]
	delete(provider, "description")
	if !exists {
		return nil, nil
	}
	s, ok := value.(string)
	if !ok || utf8.RuneCountInString(s) > 256 {
		return nil, errors.New("description must be a string of at most 256 characters")
	}
	s = strings.TrimSpace(s)
	return &s, nil
}

func (h *ResourceHandler) modelDescriptions(ctx context.Context) (map[string]string, *corev1.ConfigMap, error) {
	descriptions := map[string]string{}
	if h == nil {
		return descriptions, nil, nil
	}
	if h.referenceReader() == nil {
		return nil, nil, errors.New("configuration storage unavailable")
	}
	cm := &corev1.ConfigMap{}
	err := h.referenceReader().Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: modelConnectionMetadataName}, cm)
	if apierrors.IsNotFound(err) {
		return descriptions, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if raw := cm.Data[modelConnectionDescriptionsKey]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &descriptions); err != nil {
			return nil, nil, err
		}
		if descriptions == nil {
			descriptions = map[string]string{}
		}
	}
	return descriptions, cm, nil
}

func (h *ResourceHandler) saveModelDescription(ctx context.Context, name, description string) error {
	if h == nil || h.client == nil {
		return errors.New("configuration storage unavailable")
	}
	return retry.OnError(retry.DefaultRetry, func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
	}, func() error {
		values, cm, err := h.modelDescriptions(ctx)
		if err != nil {
			return err
		}
		if values[name] == description {
			return nil
		}
		if description == "" {
			delete(values, name)
		} else {
			values[name] = description
		}
		data, err := json.Marshal(values)
		if err != nil {
			return err
		}
		if cm == nil {
			cm = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: modelConnectionMetadataName, Namespace: h.namespace}, Data: map[string]string{modelConnectionDescriptionsKey: string(data)}}
			return h.client.Create(ctx, cm)
		}
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		cm.Data[modelConnectionDescriptionsKey] = string(data)
		return h.client.Update(ctx, cm)
	})
}

func addModelDescriptions(value any, descriptions map[string]string) {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			addModelDescriptions(item, descriptions)
		}
	case map[string]any:
		if name, ok := v["name"].(string); ok {
			delete(v, "description")
			if description := descriptions[name]; description != "" {
				v["description"] = description
			}
			return
		}
		addModelDescriptions(v["data"], descriptions)
		addModelDescriptions(v["providers"], descriptions)
	}
}
