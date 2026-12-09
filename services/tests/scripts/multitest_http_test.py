"""End-to-end regression on a seeded local dev stack with a disposable Tests DB."""
import json
import os
import secrets
import time
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
from urllib.error import HTTPError
from urllib.request import Request, urlopen

TESTS = 'http://127.0.0.1:' + str(int(os.getenv('MULTITEST_PORT', '8004')))
AUTH = 'http://127.0.0.1:8002'
CORE = 'http://127.0.0.1:8003'
PREFIX = '/v1/tests'
DIV = PREFIX + '/divisions/1001'
sessions = []


def call(method, path, token=None, body=None, status=(200,), headers=None, base=TESTS):
    h = {'Content-Type': 'application/json', **(headers or {})}
    if token:
        h['Authorization'] = 'Bearer ' + token
    req = Request(base + path, method=method, headers=h, data=None if body is None else json.dumps(body).encode())
    try:
        response = urlopen(req, timeout=20)
    except HTTPError as err:
        response = err
    with response:
        data = json.load(response)
        assert response.status in status, (method, path, response.status, data.get('error'))
        return data.get('data', data)


def login(name):
    data = call('POST', '/v1/auth/login', body={'login': name, 'password': os.environ['MULTITEST_DEV_PASSWORD'],
                'organization_id': 1001, 'division_id': 1001}, base=AUTH)
    sessions.append(data['token'])
    return data['token']


def op():
    return {'Idempotency-Key': secrets.token_hex(16)}


def run():
    admin, student, second = [login(n) for n in ('dev_admin', 'dev_student_01', 'dev_student_02')]
    directions = [d['id'] for d in call('GET', '/v1/core/directions', admin, base=CORE) if d.get('is_active', True)]
    now = datetime.now(timezone.utc)
    label = 'DEV Мультитест ' + secrets.token_hex(3)
    def source(name, direction, weight):
        qs = [{'question_id': i, 'type': 'text', 'text': f'{name} {i}', 'points': weight,
               'answers': [], 'correct_answers': ['да']} for i in range(1, 13)]
        body = {'title': label + ' ' + name, 'description': '', 'direction_id': direction, 'questions': qs}
        return call('POST', DIV+'/tests', admin, body, (201,), op()), body
    a, first_body = source('A', directions[0], 2)
    b, second_body = source('Б', directions[1], 5)
    snap_req = {'organization_id':1001, 'division_id':1001, 'date_from':(now-timedelta(days=1)).date().isoformat(),
                'date_to':(now+timedelta(days=1)).date().isoformat(), 'as_of':now.isoformat()}
    def rating():
        return call('POST','/internal/tests/ratings/snapshot',body=snap_req,headers={'X-Service-Key':os.environ['AUTH_INTERNAL_KEY']})
    before = rating()
    config = {'title':label, 'description':'', 'direction_id':-1,
              'definition':{'mode':'complex','sources':[{'test_id':a['id'],'count':5},{'test_id':b['id'],'count':10}]},
              'settings':{'published':True,'answers_visible':True,'time_limit_minutes':30,'passing_score':60,
                          'start_at':(now-timedelta(hours=1)).isoformat(),'end_at':(now+timedelta(days=1)).isoformat()}}
    key = op()
    multi = call('POST',DIV+'/multitests',admin,config,(201,),key)
    mid = multi['id']
    assert call('POST',DIV+'/multitests',admin,config,headers=key)['id']==mid
    assert multi['question_count']==15 and multi['direction_name']=='Комплексные мультитесты'
    call('POST',DIV+'/multitests',student,config,(403,),op())
    thematic = {**config,'direction_id':directions[0],'definition':{**config['definition'],'mode':'thematic'}}
    call('POST',DIV+'/multitests',admin,thematic,(409,),op())
    thematic['definition']['sources']=[{'test_id':a['id'],'count':1}]
    single=call('POST',DIV+'/multitests',admin,thematic,(201,),op())
    assert single['direction_id']==directions[0] and single['question_count']==1
    for sources in ([{'test_id':a['id'],'count':0}], [{'test_id':a['id'],'count':13}],
                    [{'test_id':mid,'count':1}], [thematic['definition']['sources'][0]]*2):
        invalid={**config,'definition':{'mode':'complex','sources':sources}}
        call('POST',DIV+'/multitests',admin,invalid,(400,409),op())
    path=DIV+'/tests/'+mid+'/attempts'
    def start(user):
        return call('POST',path,user,{'practice':False},(200,201))
    with ThreadPoolExecutor(2) as pool:
        x,y=list(pool.map(start,[student,student]))
    assert x['id']==y['id'] and x['questions']==y['questions']
    assert len(set(x['question_order']))==len(x['questions'])==15
    assert Counter(q['text'].split()[0] for q in x['questions'])=={'A':5,'Б':10}
    assert all(q['points']==1 and 'correct_answers' not in q for q in x['questions'])
    assert 'issued_multitest' not in x
    def student_row():
        rows=call('GET',DIV+'/student-catalog?direction_id=-1&limit=100',student)['items']
        return next(item for item in rows if item['id']==mid)
    assert student_row()['status']=='running' and student_row()['question_count']==15
    for q in first_body['questions']:
        q['correct_answers']=['нет']
    call('PUT',PREFIX+'/'+a['id']+'/content',admin,{**first_body,'expected_revision':a['revision']})
    edit_path=DIV+'/multitests/'+mid
    edit={**config,'expected_revision':multi['revision'],'title':label+' обновлён'}
    edit['definition']={'mode':'complex','sources':[{'test_id':a['id'],'count':3},{'test_id':b['id'],'count':10}]}
    saved=call('PUT',edit_path,admin,edit)
    call('PUT',edit_path,admin,edit,(409,))
    archived=call('PUT',PREFIX+'/'+b['id']+'/archive',admin,{'expected_revision':b['revision'],'is_archived':True})
    assert call('POST',path,second,{'practice':False},(409,))['error']=='multitest_temporarily_unavailable'
    assert start(student)['questions']==x['questions']
    shot={'test_version_id':x['test_version_id'],'completed_at':datetime.now(timezone.utc).isoformat(),'reason':'manual',
          'answers':[{'question_id':qid,'value':'да'} for qid in x['question_order'][:9]]}
    submit=PREFIX+'/attempts/'+x['id']+'/finalize'
    receipt=call('POST',submit,student,shot,(202,))
    assert call('POST',submit,student,shot,(202,))['submission_id']==receipt['submission_id']
    status=PREFIX+'/submissions/'+receipt['submission_id']
    for _ in range(80):
        result=call('GET',status,student)
        if result['calculation_status']=='ready':break
        time.sleep(.25)
    assert result['result']['score']==60 and result['result']['max_points']==15
    review=call('GET',status+'/review',student)
    assert all(q['correct_answers']==['да'] for q in review['questions'])
    row=student_row()
    assert row['status']=='completed' and not row['access']['practice_access_allowed']
    call('POST',path,student,{'practice':True},(409,))
    call('POST',path,student,{'practice':False},(409,))
    assert call('GET',DIV+'/submissions?test_id='+mid,admin)['total']==1
    assert rating()==before
    restored=call('PUT',PREFIX+'/'+b['id']+'/archive',admin,{'expected_revision':archived['revision'],'is_archived':False})
    short={**second_body,'questions':second_body['questions'][:4],'expected_revision':restored['revision']}
    changed=call('PUT',PREFIX+'/'+b['id']+'/content',admin,short)
    assert call('POST',path,second,{'practice':False},(409,))['error']=='multitest_temporarily_unavailable'
    assert call('GET',status+'/review',student)['questions']==review['questions']
    replenished=short['questions'] + [{**q,'question_id':q['question_id']+12} for q in second_body['questions'][4:]]
    call('PUT',PREFIX+'/'+b['id']+'/content',admin,{**second_body,'questions':replenished,'expected_revision':changed['revision']})
    call('DELETE',PREFIX+'/attempts/'+x['id'],admin,{'expected_revision':result['revision']},(200,))
    new=start(student)
    assert new['id']!=x['id'] and len(new['questions'])==13
    assert new['test_version_id']!=x['test_version_id']
    answers=[{'question_id':q['question_id'],'value':'нет' if q['text'].startswith('A') else 'да'} for q in new['questions']]
    fresh=call('POST',PREFIX+'/attempts/'+new['id']+'/finalize',student,
               {**shot,'test_version_id':new['test_version_id'],'completed_at':datetime.now(timezone.utc).isoformat(),'answers':answers},(202,))
    for _ in range(80):
        result=call('GET',PREFIX+'/submissions/'+fresh['submission_id'],student)
        if result['calculation_status']=='ready':break
        time.sleep(.25)
    assert result['result']['score']==100 and result['result']['max_points']==13 and rating()==before
    print('PASS composition, access, direction filters, concurrent start, isolation, archive, grading, review, rating, reset')
    print('Local sample',mid,'sources',a['id'],b['id'])


if __name__=='__main__':
    try:
        run()
    finally:
        for token in sessions:
            call('POST','/v1/auth/logout',token,base=AUTH)
