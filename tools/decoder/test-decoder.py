#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Local synthetic feasibility harness, not a production invocation interface.
import base64, hashlib, os, pathlib, subprocess, sys, tempfile, time
binary=pathlib.Path(sys.argv[1]).resolve(); fixture_dir=pathlib.Path(sys.argv[2]).resolve()
args=['-nostdin','-hide_banner','-v','error','-xerror','-max_error_rate','0','-abort_on','empty_output_stream','-threads','1','-filter_threads','1','-filter_complex_threads','1','-err_detect','explode','-protocol_whitelist','fd','-max_streams','32','-fd','3','-i','fd:','-map','0:a','-vn','-sn','-dn','-c:a','pcm_s16le','-threads','1','-f','null','-']
# Fixed descriptor mapping. Test as nobody when the local harness runs as root.
def run(p):
    fd=os.open(p,os.O_RDONLY|os.O_NOFOLLOW); before=hashlib.sha256(p.read_bytes()).digest(); start=time.monotonic()
    try:
        cmd=[str(binary),*args]
        if os.geteuid()==0: cmd=['setpriv','--reuid=65534','--regid=65534','--clear-groups',*cmd]
        assert fd==3, 'test process must not retain other descriptors'
        r=subprocess.run(cmd,pass_fds=(3,),stdin=subprocess.DEVNULL,stdout=subprocess.DEVNULL,stderr=subprocess.PIPE,timeout=300,env={'LC_ALL':'C'})
    finally: os.close(fd)
    assert hashlib.sha256(p.read_bytes()).digest()==before
    print(f'{p.name}: exit={r.returncode} {time.monotonic()-start:.3f}s',flush=True)
    if r.returncode: print(r.stderr.decode('utf-8','replace')[:1000],flush=True)
    return r.returncode
matrix=[('opus.mp4','-c:a libopus -strict experimental'),('flac.mp4','-c:a flac -strict experimental'),('pcm.mov','-c:a pcm_s16le'),('pcm.mp4','-c:a pcm_s16le'),('ac3.mp4','-c:a ac3 -f mp4'),('gsm.wav','-ar 8000 -c:a libgsm_ms'),('mp3.wav','-c:a libmp3lame'),('g722.wav','-ar 16000 -c:a g722'),('opus.caf','-c:a libopus'),('raw.ac3','-c:a ac3'),('raw.eac3','-c:a eac3'),('ac3.mka','-c:a ac3'),('wv.mka','-c:a wavpack'),('tta.mka','-c:a tta'),('mulaw.aiff','-ar 8000 -c:a pcm_mulaw'),('alaw.caf','-c:a pcm_alaw'),('mp2.mka','-c:a mp2'),('low.mp3','-ar 8000 -c:a libmp3lame -b:a 8k'),('96k.aac','-ar 96000 -c:a aac'),('stereo.m4a','-ac 2 -c:a aac -movflags faststart'),('f64.wav','-c:a pcm_f64le'),('s24.wav','-c:a pcm_s24le'),('surround.flac','-ac 6 -c:a flac')]
with tempfile.TemporaryDirectory() as d:
    d=pathlib.Path(d)
    def make(name, options):
        p=d/name
        subprocess.run(['/usr/bin/ffmpeg','-v','error','-f','lavfi','-i','sine=sample_rate=48000:duration=2',*options,str(p)],check=True)
        subprocess.run(['/usr/bin/ffmpeg','-v','error','-xerror','-i',str(p),'-f','null','-'],check=True)
        return p
    failures=[]
    for name,options in matrix:
        if run(make(name,options.split()))!=0: failures.append(name)
    print('MATRIX',len(matrix)-len(failures),'/',len(matrix),'failed:',failures,flush=True)
    for name in ['valid.m4a','valid.aac']:
        p=make(name,['-c:a','aac']); assert run(p)==0
        data=bytearray(p.read_bytes()); off=0
        if p.suffix=='.m4a':
            count=0
            while off<len(data):
                n=int.from_bytes(data[off:off+4],'big'); assert n>=8 and off+n<=len(data)
                if data[off+4:off+8]==b'mdat':data[off+8:off+n]=bytes(n-8);count+=1
                off+=n
            assert count==1
        else:
            while off<len(data):
                assert data[off+1]&1
                n=((data[off+3]&3)<<11)|(data[off+4]<<3)|(data[off+5]>>5);assert n>7 and off+n<=len(data)
                data[off+7:off+n]=bytes(n-7);off+=n
        p=d/('broken'+p.suffix);p.write_bytes(data); assert subprocess.run(['/usr/bin/ffmpeg','-v','error','-xerror','-i',str(p),'-f','null','-'],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL).returncode!=0
        assert run(p)!=0
    for name, data in [('playlist.m3u8',b'#EXTM3U\n#EXTINF:2,\nhttp://example.invalid/audio.aac\n'),('concat.ffconcat',b'ffconcat version 1.0\nfile audio.aac\n')]:
        p=d/name;p.write_bytes(data);assert run(p)!=0
    for p in sorted(fixture_dir.iterdir()):
        if p.suffix in {'.aac','.m4a','.m4b','.mp4','.flac','.opus','.ogg','.mp3'} and p.name!='truncated.mp3':
            if run(p)!=0: failures.append(p.name)
    for name in ['speech.amr','speech.awb']:
        p=d/name; p.write_bytes(base64.b64decode((fixture_dir/(name+'.b64')).read_bytes()))
        if run(p)!=0: failures.append(name)
    print('ALL POSITIVE FAILURES',failures,flush=True)
    sys.exit(bool(failures))
