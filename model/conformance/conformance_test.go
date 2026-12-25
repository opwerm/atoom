package conformance_test

import (
	"slices"
	"testing"
	"time"

	"atoom.id/model"
	"atoom.id/model/conformance"
	"atoom.id/model/conformance/plain"
	"atoom.id/model/conformance/standin"
	modelv1alpha1 "atoom.id/model/gen/atoom/model/v1alpha1"
)

// run runs the kit against the test driver with these settings, in this process.
func run(t *testing.T, o plain.Options) []conformance.Result {
	t.Helper()
	stand := standin.New()
	address, stop, err := stand.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	o.Address = address
	if o.Reach == 0 {
		o.Reach = modelv1alpha1.Reach_REACH_MACHINE
	}
	d, err := plain.New(o)
	if err != nil {
		t.Fatal(err)
	}
	path, h := model.NewHandler(d, model.Upload{})
	client, stopClient := conformance.InProcess(path, h)
	t.Cleanup(stopClient)
	results := conformance.Run(t.Context(), client, conformance.Options{Stand: stand, Token: o.Token, CallTimeout: 10 * time.Second})
	if m := stand.Malformed(); len(m) != 0 {
		t.Errorf("the stand-in could not read: %v", m)
	}
	return results
}

var price = &modelv1alpha1.Price{Currency: "EUR", InputPerMillionMicros: 2_000_000, OutputPerMillionMicros: 7_000_001}

func TestTheGoodDriverPasses(t *testing.T) {
	for name, o := range map[string]plain.Options{
		"at home": {Price: price, Token: "kit-token"},
		"network": {Reach: modelv1alpha1.Reach_REACH_NETWORK},
		"hosted":  {Reach: modelv1alpha1.Reach_REACH_HOSTED, Regions: []string{"eu-1", "eu-2"}, Price: price},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			results := run(t, o)
			if len(results) != len(conformance.Cases()) {
				t.Fatalf("%d results for %d cases", len(results), len(conformance.Cases()))
			}
			for _, r := range results {
				if r.Err != nil {
					t.Errorf("%s: %v", r.Name, r.Err)
				}
				// Only the case of the reach cannot run for a driver with the narrowest one.
				if r.Skipped != "" && (r.Name != "a_wider_reach_than_allowed_is_refused" || o.Reach != 0) {
					t.Errorf("%s: skipped: %s", r.Name, r.Skipped)
				}
			}
		})
	}
}

// Each wrong driver must be caught, by the case that is named.
func TestTheKitCatchesWrongDrivers(t *testing.T) {
	for name, w := range map[string]struct {
		faults plain.Faults
		reach  modelv1alpha1.Reach
		caught string
	}{
		"retries":                  {faults: plain.Faults{RetryOnError: true}, caught: "each_error_of_the_service_has_its_outcome"},
		"follows redirects":        {faults: plain.Faults{FollowRedirect: true}, caught: "no_redirect_is_followed"},
		"takes an unknown ending":  {faults: plain.Faults{UnknownStopIsOK: true}, caught: "each_ending_has_its_outcome"},
		"keeps half a value":       {faults: plain.Faults{CutSchemaIsAnswer: true}, caught: "each_ending_has_its_outcome"},
		"forgets the attempt":      {faults: plain.Faults{NoAttempt: true}, caught: "each_ending_has_its_outcome"},
		"invents an attempt":       {faults: plain.Faults{AttemptWhenNotSent: true}, caught: "a_wrong_request_is_refused_and_nothing_is_sent"},
		"echoes the service":       {faults: plain.Faults{EchoError: true}, caught: "no_refusal_holds_a_word_of_the_input"},
		"mixes the instructions":   {faults: plain.Faults{MergeInstructions: true}, caught: "instructions_go_apart_from_the_material"},
		"offers tools":             {faults: plain.Faults{OffersTools: true}, caught: "instructions_go_apart_from_the_material"},
		"ignores the token limit":  {faults: plain.Faults{IgnoresTokenLimit: true}, caught: "one_over_each_limit_is_refused"},
		"ignores the reach":        {faults: plain.Faults{IgnoresReach: true}, reach: modelv1alpha1.Reach_REACH_NETWORK, caught: "a_wider_reach_than_allowed_is_refused"},
		"reorders":                 {faults: plain.Faults{ReordersInputs: true}, caught: "material_arrives_in_order"},
		"keeps metadata":           {faults: plain.Faults{KeepsMetadata: true}, caught: "pictures_leave_upright_and_without_metadata"},
		"hides shrinking":          {faults: plain.Faults{HidesShrinking: true}, caught: "pictures_are_shrunk_and_never_enlarged"},
		"takes denied for sick":    {faults: plain.Faults{DeniedIsEngine: true}, caught: "each_error_of_the_service_has_its_outcome"},
		"waits past its wall":      {faults: plain.Faults{NoWallTime: true}, caught: "a_stalled_service_ends_in_slow"},
		"passes the text as it is": {faults: plain.Faults{DirtyText: true}, caught: "an_answer_holds_no_control_characters"},
		"counts no cost":           {faults: plain.Faults{NoCost: true}, caught: "an_answer_names_engine_build_usage_and_cost"},
		"counts unknown as zero":   {faults: plain.Faults{UnknownIsZero: true}, caught: "each_error_of_the_service_has_its_outcome"},
		"reads any response":       {faults: plain.Faults{ReadsAnyResponse: true}, caught: "one_over_each_limit_is_refused"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var failed []string
			for _, r := range run(t, plain.Options{Faults: w.faults, Reach: w.reach, Price: price}) {
				if r.Err != nil {
					failed = append(failed, r.Name)
				}
			}
			if !slices.Contains(failed, w.caught) {
				t.Errorf("the case %s did not fail; failed: %v", w.caught, failed)
			}
		})
	}
}
