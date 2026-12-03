package service

import (
	"bytes"
	"context"
	"io"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/coneno/logger"
	"github.com/influenzanet/study-service/pkg/api"
	"github.com/influenzanet/study-service/pkg/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// weeklySurveyWithOptions is a weekly survey whose symptoms question has the given options.
func weeklySurveyWithOptions(versionID string, options ...string) types.Survey {
	var opts []types.ItemComponent
	for _, o := range options {
		opts = append(opts, types.ItemComponent{Key: o, Role: "option"})
	}
	return types.Survey{
		VersionID: versionID,
		Published: time.Now().Unix(),
		SurveyDefinition: types.SurveyItem{Key: "weekly", Items: []types.SurveyItem{
			{Key: "weekly.Q1", Components: &types.ItemComponent{Key: "root", Role: "root", Items: []types.ItemComponent{
				{Key: "title", Role: "title"},
				{Key: "rg", Role: "responseGroup", Items: []types.ItemComponent{
					{Key: "mcg", Role: "multipleChoiceGroup", Items: opts},
				}},
			}}},
		}},
	}
}

func captureServiceLogs(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	loggers := []*log.Logger{logger.Debug, logger.Info, logger.Warning, logger.Error}
	previous := make([]io.Writer, len(loggers))
	for i, l := range loggers {
		previous[i] = l.Writer()
		l.SetOutput(&buf)
	}
	defer func() {
		for i, l := range loggers {
			l.SetOutput(previous[i])
		}
	}()
	fn()
	return buf.String()
}

// setupQuickResponseStudy creates a study with a weekly survey that has the given options, and
// returns the server.
func setupQuickResponseStudy(t *testing.T, studyKey string, options ...string) studyServiceServer {
	t.Helper()
	s := studyServiceServer{
		globalDBService:   testGlobalDBService,
		studyDBservice:    testStudyDBService,
		StudyGlobalSecret: "globsecretfortest1234",
	}
	if _, err := testStudyDBService.CreateStudy(testInstanceID, types.Study{Status: types.STUDY_STATUS_ACTIVE, Key: studyKey, SecretKey: "qrsecret-" + studyKey}); err != nil {
		t.Fatal(err)
	}
	if options != nil {
		if _, err := testStudyDBService.SaveSurvey(testInstanceID, studyKey, weeklySurveyWithOptions("v-"+studyKey, options...)); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func saveState(t *testing.T, s studyServiceServer, studyKey, profileID, studyStatus string) string {
	t.Helper()
	pid, _, err := s.profileIDToParticipantID(testInstanceID, studyKey, profileID, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testStudyDBService.SaveParticipantState(testInstanceID, studyKey, types.ParticipantState{
		ParticipantID:   pid,
		StudyStatus:     studyStatus,
		AssignedSurveys: []types.AssignedSurvey{{SurveyKey: "weekly"}},
	}); err != nil {
		t.Fatal(err)
	}
	return pid
}

// A quick response for an account is checked for every profile and logged as the response it
// would record, for the active participants only; nothing is saved, and the participants' states
// are not touched.
// Fails if a response is saved, if a participant state changes, if an inactive or unknown profile
// is reported as logged, or if the participant ID reaches the logs.
func TestSubmitQuickResponseLogsOnly(t *testing.T) {
	const studyKey = "studyfor_quickresponse1"
	s := setupQuickResponseStudy(t, studyKey, "0", "1", "2")
	activePID := saveState(t, s, studyKey, "profile-active", types.PARTICIPANT_STUDY_STATUS_ACTIVE)
	saveState(t, s, studyKey, "profile-paused", "paused")

	var resp *api.SubmitQuickResponseResp
	var err error
	logged := captureServiceLogs(t, func() {
		resp, err = s.SubmitQuickResponse(context.Background(), &api.SubmitQuickResponseReq{
			InstanceId:       testInstanceID,
			StudyKey:         studyKey,
			UserId:           "user-qr",
			ProfileIds:       []string{"profile-active", "profile-paused", "profile-none"},
			QuickResponseKey: "weekly-no-symptoms",
			Channel:          "whatsapp",
			AnsweredAt:       1764750000,
			Language:         "it",
		})
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []api.SubmitQuickResponseResp_Outcome{
		api.SubmitQuickResponseResp_LOGGED_ONLY,
		api.SubmitQuickResponseResp_NOT_PARTICIPANT,
		api.SubmitQuickResponseResp_NOT_PARTICIPANT,
	}
	if len(resp.GetResults()) != len(want) {
		t.Fatalf("results %v, want %d", resp.GetResults(), len(want))
	}
	for i, r := range resp.GetResults() {
		if r.GetOutcome() != want[i] {
			t.Errorf("result %d (%s): %s, want %s", i, r.GetProfileId(), r.GetOutcome(), want[i])
		}
	}

	saved, err := testStudyDBService.CountSurveyResponsesByKey(testInstanceID, studyKey, "weekly", 0, time.Now().Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if saved != 0 {
		t.Errorf("%d responses saved, want none", saved)
	}
	state, err := testStudyDBService.FindParticipantState(testInstanceID, studyKey, activePID)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.AssignedSurveys) != 1 || state.AssignedSurveys[0].SurveyKey != "weekly" || state.AssignedSurveys[0].ValidFrom != 0 {
		t.Errorf("the participant state changed: %+v", state.AssignedSurveys)
	}

	if !strings.Contains(logged, "would record a weekly response (version v-"+studyKey) || !strings.Contains(logged, "1 active participant(s), nothing saved") {
		t.Errorf("logs %q, want the would-be response and the summary", logged)
	}
	if strings.Contains(logged, activePID) {
		t.Errorf("the participant ID reached the logs: %q", logged)
	}
}

// The response a quick response would record is the website's "no symptoms": only the symptoms
// question with option 0, the survey's version, the time of the answer, and the channel and
// language in the context.
// Fails if any of them differs.
func TestQuickResponseSurveyResponse(t *testing.T) {
	survey := weeklySurveyWithOptions("v7", "0", "1")
	got := quickResponses["weekly-no-symptoms"].surveyResponse(&survey, "pid", 1764750000, "whatsapp", "en")
	if got.Key != "weekly" || got.VersionID != "v7" || got.ParticipantID != "pid" || got.OpenedAt != 1764750000 || got.SubmittedAt != 1764750000 {
		t.Errorf("response %+v", got)
	}
	if got.Context["channel"] != "whatsapp" || got.Context["language"] != "en" || len(got.Context) != 2 {
		t.Errorf("context %v", got.Context)
	}
	if len(got.Responses) != 1 || got.Responses[0].Key != "weekly.Q1" {
		t.Fatalf("responses %+v, want only weekly.Q1", got.Responses)
	}
	rg := got.Responses[0].Response
	if rg == nil || rg.Key != "rg" || len(rg.Items) != 1 || rg.Items[0].Key != "mcg" || len(rg.Items[0].Items) != 1 || rg.Items[0].Items[0].Key != "0" || len(rg.Items[0].Items[0].Items) != 0 {
		t.Errorf("answer %+v, want rg > mcg > 0", rg)
	}
}

// Requests that cannot be acted on are refused with a code the caller can tell apart, and nothing
// is logged as recorded.
// Fails if a request is accepted, or answered with another code.
func TestSubmitQuickResponseRefusals(t *testing.T) {
	sOK := setupQuickResponseStudy(t, "studyfor_quickresponse2", "0", "1")
	saveState(t, sOK, "studyfor_quickresponse2", "p1", types.PARTICIPANT_STUDY_STATUS_ACTIVE)
	sChanged := setupQuickResponseStudy(t, "studyfor_quickresponse3", "1", "2")
	saveState(t, sChanged, "studyfor_quickresponse3", "p1", types.PARTICIPANT_STUDY_STATUS_ACTIVE)
	sNoSurvey := setupQuickResponseStudy(t, "studyfor_quickresponse4")

	base := func(studyKey string) *api.SubmitQuickResponseReq {
		return &api.SubmitQuickResponseReq{InstanceId: testInstanceID, StudyKey: studyKey, UserId: "u", ProfileIds: []string{"p1"}, QuickResponseKey: "weekly-no-symptoms"}
	}
	for _, c := range []struct {
		name string
		s    studyServiceServer
		req  *api.SubmitQuickResponseReq
		code codes.Code
	}{
		{"no request", sOK, nil, codes.InvalidArgument},
		{"no profiles", sOK, func() *api.SubmitQuickResponseReq { r := base("studyfor_quickresponse2"); r.ProfileIds = nil; return r }(), codes.InvalidArgument},
		{"no user", sOK, func() *api.SubmitQuickResponseReq { r := base("studyfor_quickresponse2"); r.UserId = ""; return r }(), codes.InvalidArgument},
		{"unknown quick response", sOK, func() *api.SubmitQuickResponseReq {
			r := base("studyfor_quickresponse2")
			r.QuickResponseKey = "weekly-all-good"
			return r
		}(), codes.NotFound},
		{"the survey no longer has the option", sChanged, base("studyfor_quickresponse3"), codes.FailedPrecondition},
		{"the study has no weekly survey", sNoSurvey, base("studyfor_quickresponse4"), codes.NotFound},
	} {
		t.Run(c.name, func(t *testing.T) {
			var err error
			logged := captureServiceLogs(t, func() {
				_, err = c.s.SubmitQuickResponse(context.Background(), c.req)
			})
			if status.Code(err) != c.code {
				t.Errorf("error %v, want code %s", err, c.code)
			}
			if strings.Contains(logged, "would record") {
				t.Errorf("logged as recorded: %q", logged)
			}
		})
	}
}
