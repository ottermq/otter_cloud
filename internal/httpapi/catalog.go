package httpapi

import (
	"net/http"

	"github.com/ottermq/otter_cloud/internal/catalog"
)

type serviceTypeJSON struct {
	Code    catalog.ServiceType `json:"code"`
	Name    string              `json:"name"`
	Flavors []catalog.Flavor    `json:"flavors"`
	// Images are what a VM can be created from; only for VMs.
	Images []catalog.OfferedImage `json:"images,omitempty"`
}

// handleCatalog lists what can be created: each service type with its
// active flavors, and for VMs the images a node has ready. A service type
// with no flavor, or VMs with no image, is left out, so the portal never
// offers something that can't be chosen.
func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	flavors, err := catalog.ActiveFlavors(r.Context(), s.db)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	images, err := catalog.OfferedImages(r.Context(), s.db)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	byType := map[catalog.ServiceType][]catalog.Flavor{}
	for _, f := range flavors {
		byType[f.ServiceType] = append(byType[f.ServiceType], f)
	}
	types := []serviceTypeJSON{}
	for _, t := range catalog.ServiceTypes {
		fs := byType[t]
		if len(fs) == 0 || t == catalog.VM && len(images) == 0 {
			continue
		}
		st := serviceTypeJSON{Code: t, Name: t.Name(), Flavors: fs}
		if t == catalog.VM {
			st.Images = images
		}
		types = append(types, st)
	}
	writeJSON(w, http.StatusOK, map[string]any{"service_types": types})
}
