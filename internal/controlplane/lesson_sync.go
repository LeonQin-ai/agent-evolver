package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

type lessonSync struct {
	endpoint    string
	destination string
	token       string
	client      *http.Client
}

type lessonDelivery struct {
	RunID  int64
	Lesson []byte
}

type memoryLesson struct {
	RunID string `json:"run_id"`
	verifiedLesson
}

func newLessonSync(base, token string) (*lessonSync, error) {
	if token == "" {
		return nil, nil
	}
	if len(token) < 32 || len(token) > 256 {
		return nil, errors.New("LIGHT_AGENT_LESSON_TOKEN must have 32 to 256 visible ASCII bytes")
	}
	for i := 0; i < len(token); i++ {
		if token[i] < 33 || token[i] > 126 {
			return nil, errors.New("invalid LIGHT_AGENT_LESSON_TOKEN")
		}
	}
	u, err := approvedURL(base, true)
	if err != nil || u.RawQuery != "" {
		return nil, errors.New("a valid LIGHT_AGENT_LESSON_URL or LIGHT_AGENT_URL is required")
	}
	endpoint := u.JoinPath("v1", "memory", "evolution-lessons")
	return &lessonSync{endpoint.String(), sourceDigest([]byte(endpoint.String())), token, &http.Client{
		Timeout:       4 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (s *lessonSync) deliver(ctx context.Context, pending lessonDelivery) (int, string, error) {
	lesson := memoryLesson{RunID: strconv.FormatInt(pending.RunID, 10)}
	if err := strictJSON(pending.Lesson, &lesson.verifiedLesson); err != nil {
		return http.StatusBadRequest, "", err
	}
	body, err := json.Marshal(lesson)
	if err != nil {
		return http.StatusBadRequest, "", err
	}
	return s.send(ctx, s.endpoint, body, false)
}

func (s *lessonSync) send(ctx context.Context, endpoint string, body []byte, revoke bool) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.token)
	response, err := s.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return response.StatusCode, "", fmt.Errorf("lesson receiver returned HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 8193))
	if err != nil || len(data) > 8192 {
		return 0, "", errors.New("incomplete lesson acknowledgement")
	}
	var result struct {
		OK         bool   `json:"ok"`
		Duplicate  *bool  `json:"duplicate"`
		RecordID   string `json:"record_id"`
		Deprecated bool   `json:"deprecated"`
	}
	if err := strictJSON(data, &result); err != nil || !result.OK || result.Duplicate == nil ||
		!identifier.MatchString(result.RecordID) || (revoke && !result.Deprecated) {
		return 0, "", errors.New("invalid lesson acknowledgement")
	}
	return http.StatusOK, result.RecordID, nil
}

func (s *lessonSync) reconcile(ctx context.Context, e engine) error {
	if err := s.reconcileRevocations(ctx, e); err != nil {
		return err
	}
	query, cancel := context.WithTimeout(ctx, 5*time.Second)
	rows, err := e.db.Query(query, `SELECT l.run_id,l.lesson FROM evolution_lesson l
        LEFT JOIN evolution_lesson_delivery d ON d.destination=$1 AND d.run_id=l.run_id
		WHERE l.proof_version=1 AND l.revoked_at IS NULL
		  AND d.delivered_at IS NULL AND (d.next_attempt IS NULL OR d.next_attempt<=now())
          AND COALESCE(d.last_status,0) NOT IN (400,409,413,422)
        ORDER BY l.run_id LIMIT 16`, s.destination)
	if err != nil {
		cancel()
		return err
	}
	pending, err := pgx.CollectRows(rows, pgx.RowToStructByPos[lessonDelivery])
	cancel()
	if err != nil {
		return err
	}
	for _, next := range pending {
		// Record the destination before sending. A crash after a successful
		// remote write must still leave enough information to retract it.
		if _, err := e.db.Exec(ctx, `INSERT INTO evolution_lesson_delivery(destination,run_id)
			VALUES($1,$2) ON CONFLICT DO NOTHING`, s.destination, next.RunID); err != nil {
			return err
		}
		status, recordID, deliveryErr := s.deliver(ctx, next)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		save, stop := context.WithTimeout(ctx, 5*time.Second)
		_, err = e.db.Exec(save, `INSERT INTO evolution_lesson_delivery(destination,run_id,attempts,next_attempt,delivered_at,last_status,record_id)
           VALUES($1,$2,1,now()+interval '30 seconds',CASE WHEN $3=200 THEN now() END,$3,NULLIF($4,''))
           ON CONFLICT(destination,run_id) DO UPDATE SET attempts=evolution_lesson_delivery.attempts+1,
             next_attempt=now()+make_interval(secs=>LEAST(3600,30*(evolution_lesson_delivery.attempts+1))),
             delivered_at=EXCLUDED.delivered_at,last_status=EXCLUDED.last_status,record_id=EXCLUDED.record_id
           WHERE evolution_lesson_delivery.delivered_at IS NULL`, s.destination, next.RunID, status, recordID)
		stop()
		if err != nil {
			return err
		}
		if deliveryErr != nil {
			log.Printf("lesson run %d delivery: %v", next.RunID, deliveryErr)
			if status != 400 && status != 409 && status != 413 && status != 422 {
				return nil
			}
		}
	}
	return nil
}

func (s *lessonSync) reconcileRevocations(ctx context.Context, e engine) error {
	query, cancel := context.WithTimeout(ctx, 5*time.Second)
	rows, err := e.db.Query(query, `SELECT l.run_id FROM evolution_lesson l
		JOIN evolution_lesson_delivery d ON d.run_id=l.run_id AND d.destination=$1
		LEFT JOIN evolution_lesson_revocation r ON r.run_id=l.run_id AND r.destination=d.destination
		WHERE (l.revoked_at IS NOT NULL OR l.proof_version=0) AND r.delivered_at IS NULL
		AND (r.next_attempt IS NULL OR r.next_attempt<=now()) ORDER BY l.run_id LIMIT 16`, s.destination)
	if err != nil {
		cancel()
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	cancel()
	if err != nil {
		return err
	}
	for _, id := range ids {
		body := []byte(fmt.Sprintf(`{"run_id":%q}`, strconv.FormatInt(id, 10)))
		status, _, deliveryErr := s.send(ctx, s.endpoint+"/revoke", body, true)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		save, stop := context.WithTimeout(ctx, 5*time.Second)
		_, err := e.db.Exec(save, `INSERT INTO evolution_lesson_revocation(destination,run_id,attempts,next_attempt,delivered_at,last_status)
			VALUES ($1,$2,1,now()+interval '30 seconds',CASE WHEN $3=200 THEN now() END,$3)
			ON CONFLICT(destination,run_id) DO UPDATE SET attempts=evolution_lesson_revocation.attempts+1,
			next_attempt=now()+make_interval(secs=>LEAST(3600,30*(evolution_lesson_revocation.attempts+1))),
			delivered_at=EXCLUDED.delivered_at,last_status=EXCLUDED.last_status
			WHERE evolution_lesson_revocation.delivered_at IS NULL`, s.destination, id, status)
		stop()
		if err != nil {
			return err
		}
		if deliveryErr != nil {
			log.Printf("lesson run %d retraction: %v", id, deliveryErr)
		}
	}
	return nil
}

func (s *lessonSync) revocations(e engine) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		var data []byte
		err := e.db.QueryRow(req.Context(), `SELECT COALESCE(jsonb_agg(to_jsonb(x) ORDER BY x.run_id DESC),'[]'::jsonb)
			FROM (SELECT d.run_id,COALESCE(l.revoke_reason,'legacy_unverified') AS reason,
			COALESCE(r.attempts,0) AS attempts,r.last_status,r.next_attempt,r.delivered_at
			FROM evolution_lesson_delivery d JOIN evolution_lesson l ON l.run_id=d.run_id
			LEFT JOIN evolution_lesson_revocation r ON r.run_id=d.run_id AND r.destination=d.destination
			WHERE d.destination=$1 AND (l.revoked_at IS NOT NULL OR l.proof_version=0)
			ORDER BY d.run_id DESC LIMIT 100) x`, s.destination).Scan(&data)
		if err != nil {
			dbError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, json.RawMessage(data))
	}
}

func (s *lessonSync) status(e engine) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		var data []byte
		err := e.db.QueryRow(req.Context(), `SELECT COALESCE(jsonb_agg(to_jsonb(x) ORDER BY x.run_id DESC),'[]'::jsonb)
			FROM (SELECT run_id,attempts,last_status,next_attempt,delivered_at,record_id
				FROM evolution_lesson_delivery WHERE destination=$1 ORDER BY run_id DESC LIMIT 100) x`, s.destination).Scan(&data)
		if err != nil {
			dbError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, json.RawMessage(data))
	}
}

func (s *lessonSync) work(ctx context.Context, e engine) {
	ticks := time.NewTicker(15 * time.Second)
	defer ticks.Stop()
	for ctx.Err() == nil {
		if err := s.reconcile(ctx, e); err != nil && ctx.Err() == nil {
			log.Printf("Memory OS delivery: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks.C:
		}
	}
}
