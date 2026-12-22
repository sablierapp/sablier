package api

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/sablierapp/sablier/pkg/sablier"
)

// InstancesHealthRequest holds the query parameters of the instances health endpoint.
type InstancesHealthRequest struct {
	Names []string `form:"names"`
	Group string   `form:"group"`
}

// InstancesHealthResponse is the JSON body of the instances health endpoint.
type InstancesHealthResponse struct {
	// Status is "healthy" or "unhealthy".
	Status    string                   `json:"status"`
	Instances []InstanceHealthResponse `json:"instances"`
}

// InstanceHealthResponse is the health of one instance.
type InstanceHealthResponse struct {
	Name string `json:"name"`
	// State is "ready", "idle", "starting" or "failing".
	State string `json:"state"`
	// Message explains the state, if there is something to explain.
	Message string `json:"message,omitempty"`
	// Optional marks an instance that does not affect the status.
	Optional bool `json:"optional,omitempty"`
}

// InstancesHealth registers the instances health endpoint.
//
// @Summary      Instances health
// @Description  Health of the requested instances for an external health check. Returns 200 when every instance is ready, starting, or idle (stopped because nobody uses it, and started by the next request), and 503 when one is failing. It never starts an instance nor extends a session. Provide either `names` or `group`, never both.
// @ID           getInstancesHealth
// @Tags         instances
// @Produce      json
// @Param        names  query  []string  false  "Instance name(s); repeat for multiple. An 'optional:' prefix makes an instance not affect the status. Mutually exclusive with group."
// @Param        group  query  string    false  "Group name. Mutually exclusive with names."
// @Success      200  {object}  InstancesHealthResponse
// @Failure      400  {object}  rfc7807.Problem  "Validation error"
// @Failure      404  {object}  rfc7807.Problem  "Group not found, or instance not managed"
// @Failure      500  {object}  rfc7807.Problem  "Internal error"
// @Failure      503  {object}  InstancesHealthResponse  "At least one instance is failing"
// @Router       /api/instances/health [get]
func InstancesHealth(router *gin.RouterGroup, s *ServeStrategy) {
	router.GET("/instances/health", func(c *gin.Context) {
		var request InstancesHealthRequest
		if err := c.ShouldBindQuery(&request); err != nil {
			AbortWithProblemDetail(c, ProblemValidation(err))
			return
		}
		if len(request.Names) == 0 && request.Group == "" {
			AbortWithProblemDetail(c, ProblemValidation(errors.New("'names' or 'group' query parameter must be set")))
			return
		}
		if len(request.Names) > 0 && request.Group != "" {
			AbortWithProblemDetail(c, ProblemValidation(errors.New("'names' and 'group' query parameters are both set, only one must be set")))
			return
		}

		var report *sablier.HealthReport
		var err error
		if request.Group != "" {
			report, err = s.Sablier.GroupHealth(c.Request.Context(), request.Group)
		} else {
			report, err = s.Sablier.InstancesHealth(c.Request.Context(), request.Names)
		}
		if groupNotFound, ok := errors.AsType[sablier.ErrGroupNotFound](err); ok {
			AbortWithProblemDetail(c, ProblemGroupNotFound(groupNotFound))
			return
		}
		if notManaged, ok := errors.AsType[sablier.ErrInstanceNotManaged](err); ok {
			AbortWithProblemDetail(c, ProblemInstanceNotManaged(notManaged))
			return
		}
		if err != nil {
			AbortWithProblemDetail(c, ProblemError(err))
			return
		}

		response := InstancesHealthResponse{Status: "healthy", Instances: make([]InstanceHealthResponse, 0, len(report.Instances))}
		for _, i := range report.Instances {
			response.Instances = append(response.Instances, InstanceHealthResponse{
				Name: i.Name, State: string(i.State), Message: i.Message, Optional: i.Optional,
			})
		}
		status := http.StatusOK
		if !report.Healthy() {
			response.Status = "unhealthy"
			status = http.StatusServiceUnavailable
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(status, response)
	})
}
