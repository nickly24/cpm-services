"""Exercise the placement draw, grading, practice and publication on the local CPM dev stack.

Requires the synthetic development seed and running Tests, Calculate, Ratings and
their dependencies. Retains the sample test and a separate synthetic rating division.
"""
import secrets
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta
from zoneinfo import ZoneInfo

import http_test as base
import workflow_test as flow


def configure(admin, doc, division, limit):
    settings = base.settings_body(doc['revision'], answers=True)
    settings['question_limit'] = limit
    return base.api(f'/divisions/{division}/tests/{doc["id"]}/settings', admin, 'PUT', settings)


def publish_rating(admin, student, division, test_id, expected):
    prefix = f'/v1/ratings/divisions/{division}'
    origin = 'http://127.0.0.1:8012'
    today = datetime.now(ZoneInfo('Europe/Moscow')).date()
    job = base.request(prefix + '/jobs', admin, 'POST',
                       {'date_from': (today - timedelta(days=1)).isoformat(), 'date_to': today.isoformat()},
                       202, base.key(), origin)['data']['job']
    def completed():
        state = base.request(prefix + '/jobs/' + job['id'], admin, origin=origin)['data']
        if state['status'] in ('failed', 'superseded', 'cancelled'):
            raise RuntimeError(f"Rating failed: {state['status']} {state.get('error_code')}")
        return state['status'] == 'completed'
    flow.wait_for(completed, 'rating published', timeout=60)
    rating = base.request(prefix + '/me', student, origin=origin)['data']['rating']['rating']
    assert rating['tests']['rating'] == expected
    detail, = rating['tests']['details']
    assert detail['test_id'] == test_id and detail['score'] == expected


def run():
    admin = base.login('dev_admin')
    first = base.login('dev_student_01')
    assert base.core('/organization/test-settings', admin)['recalculate_on_test_change']
    suffix = secrets.token_hex(4)
    division = base.core('/divisions', admin, 'POST', {'name': 'DEV выборка ' + suffix}, 201)['id']
    login = 'dev_draw_' + suffix
    base.core(f'/divisions/{division}/users', admin, 'POST', {
        'role': 'student', 'full_name': 'DEV Проверка выборки', 'login': login, 'password': base.password,
        'class': 10, 'school_id': 1001, 'tg_name': ''}, 201)
    second = base.login(login, division)
    questions = [dict(base.questions()[0], question_id=i, points=2, text=f'Вопрос {i}') for i in range(1, 101)]
    doc = base.api('/divisions/1001/tests', admin, 'POST', {
        'title': 'DEV Случайные вопросы ' + suffix, 'description': '', 'direction_id': 1001,
        'questions': questions}, 201, base.key())
    test_id = doc['id']
    print(f'Local sample {test_id}, second division {division}', flush=True)
    doc = base.api(f'/divisions/{division}/tests/{test_id}/attach', admin, 'POST',
                   {'expected_revision': doc['revision']})
    doc = configure(admin, doc, 1001, 20)
    doc = configure(admin, doc, division, 40)
    path = f'/divisions/1001/tests/{test_id}/attempts'
    with ThreadPoolExecutor(2) as pool:
        starts = list(pool.map(lambda _: flow.race_request('/v1/tests' + path, first, {'practice': False}), range(2)))
    assert all(code in (200, 201) for code, _ in starts)
    a, replay = (body['data'] for _, body in starts)
    b = flow.start(second, test_id, division)
    assert a['id'] == replay['id'] and a['question_order'] == replay['question_order']
    for attempt, count in ((a, 20), (b, 40)):
        assert len(set(attempt['question_order'])) == len(attempt['questions']) == count
        assert [q['question_id'] for q in attempt['questions']] == attempt['question_order']
        assert attempt['settings_snapshot']['question_limit'] == count
    doc = configure(admin, doc, 1001, 30)
    assert base.api(path, first, 'POST', {'practice': False})['question_order'] == a['question_order']
    other = base.login('dev_student_02')
    assert len(flow.start(other, test_id)['questions']) == 30
    answers_a = [{'question_id': q, 'value': 'a'} for q in a['question_order'][:15]]
    answers_b = [{'question_id': q, 'value': 'a'} for q in b['question_order']]
    excluded = min(set(b['question_order']) - set(a['question_order']))
    invalid = {'question_id': excluded, 'value': 'a'}
    prefix = '/attempts/' + a['id']
    base.api(prefix + '/answer', first, 'PATCH', invalid, 400)
    base.api(prefix + '/answers', first, 'PATCH', {'answers': [invalid]}, 400)
    base.api(prefix + '/commits', first, 'POST', {'commits': [dict(invalid, commit_id=secrets.token_hex(16),
             sequence=1, answered_at=flow.now())]}, 400)
    base.api(prefix + '/finalize', first, 'POST', flow.snapshot(a, [invalid]), 400)
    assert not base.api(prefix, first)['answers']

    ids = []
    for attempt, token, answers, score, maximum in ((a, first, answers_a, 75, 40), (b, second, answers_b, 100, 80)):
        shot = flow.snapshot(attempt, answers)
        submit = '/attempts/' + attempt['id'] + '/finalize'
        accepted = base.api(submit, token, 'POST', shot, 202)
        sid = accepted['submission_id']
        assert base.api(submit, token, 'POST', shot, 202)['submission_id'] == sid
        ready = flow.wait_ready(sid, token, score)
        assert ready['result']['max_points'] == maximum
        assert ready['issued_question_count'] == len(attempt['questions'])
        review = base.api('/submissions/' + sid + '/review', token)
        assert set(q['question_id'] for q in review['questions']) == set(attempt['question_order'])
        ids.append(sid)
    publish_rating(admin, second, division, test_id, 100)

    def change(bank):
        for q in bank:
            if q['question_id'] == excluded:
                for opt in q['answers']:
                    opt['is_correct'] = opt['id'] == 'b'
    content = base.api('/' + test_id + '/content', admin)
    change(content['questions'])
    payload = {k: content[k] for k in ('title', 'description', 'direction_id', 'questions')}
    base.api('/' + test_id + '/content', admin, 'PUT', dict(payload, expected_revision=content['revision']))
    changed = flow.wait_ready(ids[1], second, 97)
    assert changed['calculation_revision'] == 2 and changed['result']['earned_points'] == 78
    original = base.api('/submissions/' + ids[0], first)
    assert original['calculation_revision'] == 1 and original['result']['score'] == 75
    publish_rating(admin, second, division, test_id, 97)

    practice = flow.start(first, test_id, practice=True)
    assert len(practice['questions']) == 30
    practice_path = '/attempts/' + practice['id']
    question = practice['question_order'][0]
    base.api(practice_path + '/practice-answer', first, 'POST',
             {'question_id': question, 'value': 'b' if question == excluded else 'a'})
    finished = base.api(practice_path + '/submit', first, 'POST', {})
    assert finished['result']['max_points'] == 60 and finished['result']['earned_points'] == 2
    print('PASS: two placements, concurrent start, resume, future settings, boundaries, official grading, review, practice, selective regrade and two rating publications.')


if __name__ == '__main__':
    try:
        run()
    finally:
        for token in base.sessions:
            base.request('/v1/auth/logout', token, 'POST', {}, origin=base.AUTH)
