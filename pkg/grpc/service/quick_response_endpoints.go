package service

// Quick responses: predefined answers to a survey that a participant gives in one action outside
// the survey page, such as the "No symptoms" button of the weekly WhatsApp reminder. The service
// that received the answer (messaging) names the quick response, the study and the account with
// all its profiles; what the answer means in the survey, and which profiles it is recorded for,
// is decided here.
//
// For now nothing is saved: a quick response is checked and built as it would be recorded, and
// logged. All the profiles of an account share its e-mail address and WhatsApp number, so one
// answer cannot say whose week it reports; until that is decided (PLAN_quick_weekly_report.md
// §8.1), recording it could put "no symptoms" on someone who was ill.

import (
	"context"
	"errors"
	"time"

	"github.com/coneno/logger"
	"github.com/influenzanet/study-service/pkg/api"
	"github.com/influenzanet/study-service/pkg/types"
	"go.mongodb.org/mongo-driver/mongo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// quickResponse is a predefined answer: one option of one question of a survey.
type quickResponse struct {
	surveyKey string
	// itemKey is the question the answer is for.
	itemKey string
	// optionPath is the path of component keys from the question's components down to the
	// chosen option, in the shape the survey engine gives the response: response group, choice
	// group, option.
	optionPath []string
}

// quickResponses are the quick responses study-service knows, by key.
var quickResponses = map[string]quickResponse{
	// "No symptoms" in the weekly survey: option "0" of the symptoms question.
	"weekly-no-symptoms": {surveyKey: "weekly", itemKey: "weekly.Q1", optionPath: []string{"rg", "mcg", "0"}},
}

// SubmitQuickResponse checks a quick response for every profile of the account and logs the
// response it would record. See the package comment of this file: nothing is saved for now, and
// every active profile gets LOGGED_ONLY.
func (s *studyServiceServer) SubmitQuickResponse(ctx context.Context, req *api.SubmitQuickResponseReq) (*api.SubmitQuickResponseResp, error) {
	if req == nil || req.InstanceId == "" || req.StudyKey == "" || req.UserId == "" || req.QuickResponseKey == "" || len(req.ProfileIds) == 0 {
		return nil, status.Error(codes.InvalidArgument, "missing argument")
	}
	qr, ok := quickResponses[req.QuickResponseKey]
	if !ok {
		return nil, status.Error(codes.NotFound, "unknown quick response")
	}

	survey, err := s.studyDBservice.FindCurrentSurveyDef(req.InstanceId, req.StudyKey, qr.surveyKey, false)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, status.Error(codes.NotFound, "survey of the quick response not found")
		}
		return nil, status.Error(codes.Internal, err.Error())
	}
	if !qr.answerExists(survey) {
		logger.Error.Printf("quick response %s: study=%s survey %s version %s no longer has the answer it records (%s %v)",
			req.QuickResponseKey, req.StudyKey, qr.surveyKey, survey.VersionID, qr.itemKey, qr.optionPath)
		return nil, status.Error(codes.FailedPrecondition, "the survey no longer has the quick response's answer")
	}

	answeredAt := req.AnsweredAt
	if answeredAt <= 0 {
		answeredAt = time.Now().Unix()
	}

	resp := &api.SubmitQuickResponseResp{}
	active := 0
	for i, profileID := range req.ProfileIds {
		outcome := api.SubmitQuickResponseResp_NOT_PARTICIPANT
		participantID, _, err := s.profileIDToParticipantID(req.InstanceId, req.StudyKey, profileID, true)
		if err != nil {
			return nil, status.Error(codes.Internal, "could not compute participant id")
		}
		pState, err := s.studyDBservice.FindParticipantState(req.InstanceId, req.StudyKey, participantID)
		if err == nil && pState.StudyStatus == types.PARTICIPANT_STUDY_STATUS_ACTIVE {
			active++
			response := qr.surveyResponse(survey, participantID, answeredAt, req.Channel, req.Language)
			// The participant ID is not logged: next to the user ID, it would link the account
			// to its responses in the logs.
			logger.Info.Printf("quick response %s: study=%s user=%s profile %d of %d: would record a %s response (version %s, %d item, channel %q); not saved, logged only until the rule for accounts with several profiles is decided",
				req.QuickResponseKey, req.StudyKey, req.UserId, i+1, len(req.ProfileIds), response.Key, response.VersionID, len(response.Responses), req.Channel)
			outcome = api.SubmitQuickResponseResp_LOGGED_ONLY
		}
		resp.Results = append(resp.Results, &api.SubmitQuickResponseResp_ProfileResult{ProfileId: profileID, Outcome: outcome})
	}
	logger.Info.Printf("quick response %s: study=%s user=%s channel=%q: %d profile(s), %d active participant(s), nothing saved",
		req.QuickResponseKey, req.StudyKey, req.UserId, req.Channel, len(req.ProfileIds), active)
	return resp, nil
}

// answerExists tells whether the survey still has the question and the option the quick response
// records: a survey changed so that the answer no longer exists must not receive it.
func (qr quickResponse) answerExists(survey *types.Survey) bool {
	if survey == nil {
		return false
	}
	item := findSurveyItemByKey(&survey.SurveyDefinition, qr.itemKey)
	if item == nil || item.Components == nil || len(qr.optionPath) == 0 {
		return false
	}
	current := item.Components
	for i, key := range qr.optionPath {
		var next *types.ItemComponent
		if i == len(qr.optionPath)-1 {
			// The option is a direct child of its choice group.
			next = directComponent(current, key)
		} else {
			next = findComponentBelow(current, key)
		}
		if next == nil {
			return false
		}
		current = next
	}
	return true
}

// surveyResponse is the response the quick response records: only its question, with the chosen
// option, as the survey engine gives a choice. There is no screen timing to record, so the
// response has no meta; the context names the channel and the language, like the website's.
func (qr quickResponse) surveyResponse(survey *types.Survey, participantID string, answeredAt int64, channel, language string) types.SurveyResponse {
	responseContext := map[string]string{}
	if channel != "" {
		responseContext["channel"] = channel
	}
	if language != "" {
		responseContext["language"] = language
	}
	var answer *types.ResponseItem
	for i := len(qr.optionPath) - 1; i >= 0; i-- {
		node := &types.ResponseItem{Key: qr.optionPath[i]}
		if answer != nil {
			node.Items = []*types.ResponseItem{answer}
		}
		answer = node
	}
	return types.SurveyResponse{
		Key:           survey.SurveyDefinition.Key,
		ParticipantID: participantID,
		VersionID:     survey.VersionID,
		OpenedAt:      answeredAt,
		SubmittedAt:   answeredAt,
		Responses:     []types.SurveyItemResponse{{Key: qr.itemKey, Response: answer}},
		Context:       responseContext,
	}
}

func findSurveyItemByKey(item *types.SurveyItem, key string) *types.SurveyItem {
	if item == nil {
		return nil
	}
	if item.Key == key {
		return item
	}
	for i := range item.Items {
		if found := findSurveyItemByKey(&item.Items[i], key); found != nil {
			return found
		}
	}
	return nil
}

// findComponentBelow finds the first component with the key below root (root excluded).
func findComponentBelow(root *types.ItemComponent, key string) *types.ItemComponent {
	for i := range root.Items {
		child := &root.Items[i]
		if child.Key == key {
			return child
		}
		if found := findComponentBelow(child, key); found != nil {
			return found
		}
	}
	return nil
}

func directComponent(root *types.ItemComponent, key string) *types.ItemComponent {
	for i := range root.Items {
		if root.Items[i].Key == key {
			return &root.Items[i]
		}
	}
	return nil
}
