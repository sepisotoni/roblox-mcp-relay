package main

import (
 "bytes"
 "context"
 "crypto/rand"
 "crypto/subtle"
 "encoding/hex"
 "encoding/json"
 "errors"
 "fmt"
 "io"
 "log"
 "net/http"
 "net/url"
 "os"
 "os/signal"
 "strings"
 "sync"
 "syscall"
 "time"
)
const maxBody=8<<20
const chunkSize=32<<10
const heartbeatTimeout=30*time.Second
const maxStreams=8
type job struct { ID, Method, Query string; Header http.Header; Body []byte }
type frame struct { Status int; Header http.Header; Data []byte; End, Abort bool }
type pending struct { job job; frames chan frame; done, alive, claimed, handoffFailed chan struct{}; claimOnce sync.Once }
type relay struct { agentKey,clientKey string; mu sync.Mutex; active map[string]*pending; queue chan *pending; slots, streams chan struct{} }
func secret(name string) string {
 s:=os.Getenv(name)
 if strings.TrimSpace(s)=="" {log.Fatalf("%s must not be empty",name)}
 return s
}
func authorized(w http.ResponseWriter,r *http.Request,key string) bool {
 if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")),[]byte("Bearer "+key))!=1 {
 w.Header().Set("WWW-Authenticate","Bearer realm=\"Roblox MCP relay\""); http.Error(w,"unauthorized",401); return false
 }
 return true
}
func headers(h http.Header) http.Header {
 out:=h.Clone()
 for _,v:=range h.Values("Connection"){for _,s:=range strings.Split(v,","){out.Del(strings.TrimSpace(s))}}
 for _,s:=range []string{"Connection","Proxy-Connection","Keep-Alive","Proxy-Authenticate","Proxy-Authorization","Te","Trailer","Transfer-Encoding","Upgrade","Authorization","Cookie","Set-Cookie","Content-Length","Origin","Referer","Forwarded","X-Forwarded-For","X-Forwarded-Host","X-Forwarded-Proto"}{out.Del(s)}
 return out
}
func newID() string { b:=make([]byte,16); if _,e:=rand.Read(b);e!=nil{panic(e)}; return hex.EncodeToString(b)}
func (s *relay) mcp(w http.ResponseWriter,r *http.Request){
 if !authorized(w,r,s.clientKey){return}
 if r.Header.Get("Origin")!=""{http.Error(w,"browser origins not supported",403);return}
 if r.Method!="POST"&&r.Method!="GET"&&r.Method!="DELETE"{http.Error(w,"method not allowed",405);return}
 select{case s.slots<-struct{}{}:defer func(){<-s.slots}();default:http.Error(w,"relay busy",503);return}
 if r.Method=="GET"{select{case s.streams<-struct{}{}:defer func(){<-s.streams}();default:http.Error(w,"stream limit reached",503);return}}
 body,e:=io.ReadAll(http.MaxBytesReader(w,r.Body,maxBody)); if e!=nil{var tooLarge *http.MaxBytesError;if errors.As(e,&tooLarge){http.Error(w,"oversized request",413)}else{http.Error(w,"request body read failed",400)};return}
 p:=&pending{job:job{newID(),r.Method,r.URL.RawQuery,headers(r.Header),body},frames:make(chan frame,8),done:make(chan struct{}),alive:make(chan struct{},1),claimed:make(chan struct{}),handoffFailed:make(chan struct{},1)}
 s.mu.Lock();s.active[p.job.ID]=p;s.mu.Unlock()
 defer func(){close(p.done);s.mu.Lock();delete(s.active,p.job.ID);s.mu.Unlock()}()
 wait:=time.NewTimer(12*time.Second);defer wait.Stop()
 select{case s.queue<-p:case <-wait.C:http.Error(w,"agent unavailable",503);return;case <-r.Context().Done():return}
 ack:=time.NewTimer(75*time.Second);defer ack.Stop()
 select{case <-p.claimed:case <-p.handoffFailed:http.Error(w,"agent handoff failed",502);return;case <-ack.C:http.Error(w,"agent did not acknowledge job",504);return;case <-r.Context().Done():return}
 first:=time.NewTimer(110*time.Second);defer first.Stop()
 idle:=time.NewTimer(heartbeatTimeout);defer idle.Stop()
 resetIdle:=func(){if !idle.Stop(){select{case <-idle.C:default:}};idle.Reset(heartbeatTimeout)}
 var f frame
 waiting:
 for{select{case f=<-p.frames:resetIdle();break waiting;case <-p.alive:resetIdle();case <-idle.C:http.Error(w,"agent heartbeat lost",504);return;case <-first.C:http.Error(w,"agent response timeout",504);return;case <-r.Context().Done():return}}
 if f.Abort{http.Error(w,"upstream aborted",502);return}
 if f.Status<200||f.Status>599{http.Error(w,"invalid upstream response",502);return}
 for k,vs:=range headers(f.Header){for _,v:=range vs{w.Header().Add(k,v)}}
 rc:=http.NewResponseController(w)
 _=rc.SetWriteDeadline(time.Now().Add(20*time.Second))
 w.Header().Set("Cache-Control","no-store");w.WriteHeader(f.Status)
 if e:=rc.Flush();e!=nil{panic(http.ErrAbortHandler)}
 _=rc.SetWriteDeadline(time.Time{})
 writeFrame:=func(f frame){
 if f.Abort{panic(http.ErrAbortHandler)}
 if len(f.Data)>0{_=rc.SetWriteDeadline(time.Now().Add(20*time.Second));if _,e:=w.Write(f.Data);e!=nil{panic(http.ErrAbortHandler)};if e:=rc.Flush();e!=nil{panic(http.ErrAbortHandler)};_=rc.SetWriteDeadline(time.Time{})}
 }
 writeFrame(f);if f.End{return}
 for{select{case <-r.Context().Done():return;case <-p.alive:resetIdle();case <-idle.C:panic(http.ErrAbortHandler);case f=<-p.frames:resetIdle();writeFrame(f);if f.End{return}}}
}
func (s *relay) poll(w http.ResponseWriter,r *http.Request){
 if !authorized(w,r,s.agentKey){return}
 if r.Method!="GET"{http.Error(w,"method",405);return}
 t:=time.NewTimer(20*time.Second);defer t.Stop()
 for{select{case <-r.Context().Done():return;case <-t.C:w.WriteHeader(204);return;case p:=<-s.queue:
 select{case <-p.done:continue;default:}
 w.Header().Set("Content-Type","application/json");_=http.NewResponseController(w).SetWriteDeadline(time.Now().Add(50*time.Second));if e:=json.NewEncoder(w).Encode(p.job);e!=nil{select{case p.handoffFailed<-struct{}{}:default:}};return}}
}
func (s *relay) reply(w http.ResponseWriter,r *http.Request){
 if !authorized(w,r,s.agentKey){return}
 id:=strings.TrimPrefix(r.URL.Path,"/agent/reply/")
 s.mu.Lock();p:=s.active[id];s.mu.Unlock()
 if p==nil{http.Error(w,"request ended",410);return}
 select{case <-p.done:http.Error(w,"request ended",410);return;default:}
 if r.Method=="PUT"{won:=false;p.claimOnce.Do(func(){won=true;close(p.claimed)});if !won{http.Error(w,"already claimed",409);return};w.WriteHeader(204);return}
 select{case <-p.claimed:default:http.Error(w,"job not acknowledged",409);return}
 if r.Method=="GET"{select{case p.alive<-struct{}{}:default:};w.WriteHeader(204);return}
 if r.Method!="POST"{http.Error(w,"method",405);return}
 var f frame
 if e:=json.NewDecoder(http.MaxBytesReader(w,r.Body,256<<10)).Decode(&f);e!=nil||len(f.Data)>chunkSize{http.Error(w,"bad frame",400);return}
 select{case <-p.done:http.Error(w,"request ended",410);case <-r.Context().Done():case p.frames<-f:w.WriteHeader(204)}
}
func server(){
 s:=&relay{agentKey:secret("AGENT_TOKEN"),clientKey:secret("MCP_TOKEN"),active:make(map[string]*pending),queue:make(chan *pending),slots:make(chan struct{},32),streams:make(chan struct{},maxStreams)}
 if s.agentKey==s.clientKey{log.Fatal("tokens must differ")}
 mux:=http.NewServeMux()
 mux.HandleFunc("/healthz",func(w http.ResponseWriter,r *http.Request){w.Write([]byte("ok"))})
 mux.HandleFunc("/mcp",s.mcp);mux.HandleFunc("/agent/poll",s.poll);mux.HandleFunc("/agent/reply/",s.reply)
 port:=os.Getenv("PORT");if port==""{port="8001"}
 log.Fatal((&http.Server{Addr:":"+port,Handler:mux,ReadHeaderTimeout:10*time.Second,IdleTimeout:65*time.Second,MaxHeaderBytes:64<<10}).ListenAndServe())
}
func remoteRequest(ctx context.Context,c *http.Client,method,endpoint,key string,body io.Reader)(*http.Response,error){
 req,e:=http.NewRequestWithContext(ctx,method,endpoint,body);if e!=nil{return nil,e}
 req.Header.Set("Authorization","Bearer "+key);if body!=nil{req.Header.Set("Content-Type","application/json")};return c.Do(req)
}
func runJob(parent context.Context,c,local *http.Client,base,key,upstream string,j job){
 ctx,cancel:=context.WithCancel(parent);defer cancel()
 endpoint:=base+"/agent/reply/"+j.ID
 ackCtx,ackCancel:=context.WithTimeout(ctx,10*time.Second);ack,ackErr:=remoteRequest(ackCtx,c,"PUT",endpoint,key,nil);if ackErr!=nil{ackCancel();return};ack.Body.Close();ackCancel();if ack.StatusCode!=204{return}
 send:=func(f frame)bool{b,e:=json.Marshal(f);if e!=nil{return false};sub,stop:=context.WithTimeout(ctx,45*time.Second);defer stop();res,e:=remoteRequest(sub,c,"POST",endpoint,key,bytes.NewReader(b));if e!=nil{return false};res.Body.Close();return res.StatusCode==204}
 go func(){ticker:=time.NewTicker(10*time.Second);defer ticker.Stop();for{select{case <-ctx.Done():return;case <-ticker.C:
 sub,stop:=context.WithTimeout(ctx,8*time.Second);r,e:=remoteRequest(sub,c,"GET",endpoint,key,nil);if e==nil{r.Body.Close();if r.StatusCode==410{stop();cancel();return}};stop()}}}()
 target:=upstream;if j.Query!=""{target+="?"+j.Query}
 req,e:=http.NewRequestWithContext(ctx,j.Method,target,bytes.NewReader(j.Body));if e!=nil{send(frame{Status:502,End:true});return}
 req.Header=headers(j.Header)
 res,e:=local.Do(req);if e!=nil{send(frame{Status:502,Header:http.Header{"Content-Type":{"text/plain"}},Data:[]byte("local MCP unavailable"),End:true});return}
 defer res.Body.Close()
 if !send(frame{Status:res.StatusCode,Header:headers(res.Header)}){return}
 b:=make([]byte,chunkSize)
 for{n,e:=res.Body.Read(b);if n>0&&!send(frame{Data:b[:n]}){return};if e!=nil{if !errors.Is(e,io.EOF){log.Print("local stream interrupted");send(frame{Abort:true});return};send(frame{End:true});return}}
}
func agent(){
 key:=secret("AGENT_TOKEN");base:=strings.TrimRight(os.Getenv("RELAY_URL"),"/");u,e:=url.Parse(base)
 if e!=nil||u.Host==""||(u.Scheme!="https"&&!(u.Scheme=="http"&&(u.Hostname()=="127.0.0.1"||u.Hostname()=="localhost"))){log.Fatal("RELAY_URL must be HTTPS (HTTP allowed only for local testing)")}
 upstream:="http://127.0.0.1:8000/mcp"
 if v:=os.Getenv("LOCAL_MCP_URL");v!=""{u,e:=url.Parse(v);if e!=nil||u.Scheme!="http"||u.Hostname()!="127.0.0.1"||u.Path!="/mcp"||u.RawQuery!=""||u.User!=nil{log.Fatal("LOCAL_MCP_URL must be loopback HTTP /mcp")};upstream=v}
 ctx,stop:=signal.NotifyContext(context.Background(),os.Interrupt,syscall.SIGTERM);defer stop()
 noRedirect:=func(*http.Request,[]*http.Request)error{return http.ErrUseLastResponse}
 transport:=http.DefaultTransport.(*http.Transport).Clone();transport.ResponseHeaderTimeout=30*time.Second
 c:=&http.Client{CheckRedirect:noRedirect,Transport:transport}
 local:=&http.Client{CheckRedirect:noRedirect,Transport:&http.Transport{ResponseHeaderTimeout:90*time.Second,DisableCompression:true}}
 slots:=make(chan struct{},32);log.Print("agent started; polling relay")
 for ctx.Err()==nil{
 select{case slots<-struct{}{}:case <-ctx.Done():return}
 sub,cancel:=context.WithTimeout(ctx,75*time.Second)
 r,e:=remoteRequest(sub,c,"GET",base+"/agent/poll",key,nil)
 if e==nil&&r.StatusCode==200{var j job;e=json.NewDecoder(io.LimitReader(r.Body,12<<20)).Decode(&j);r.Body.Close();cancel();if e==nil{go func(){defer func(){<-slots}();runJob(ctx,c,local,base,key,upstream,j)}();continue};log.Printf("job decode failed: %v",e)} else if e==nil{r.Body.Close();if r.StatusCode==204{cancel();<-slots;continue};log.Printf("poll status %d",r.StatusCode)}
 cancel();<-slots;select{case <-ctx.Done():return;case <-time.After(3*time.Second):}
 }
}
func main(){
 if len(os.Args)==1 && os.Getenv("PORT")!=""{server();return}
 if len(os.Args)!=2{fmt.Fprintln(os.Stderr,"usage: relay server|agent");os.Exit(2)}
 switch os.Args[1]{case "server":server();case "agent":agent();default:log.Fatal("unknown mode")}
}
