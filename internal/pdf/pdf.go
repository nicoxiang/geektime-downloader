package pdf

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/device"

	"github.com/nicoxiang/geektime-downloader/internal/config"
	"github.com/nicoxiang/geektime-downloader/internal/geektime"
	"github.com/nicoxiang/geektime-downloader/internal/pkg/filenamify"
	"github.com/nicoxiang/geektime-downloader/internal/pkg/logger"
)

// PDFExtension ...
const PDFExtension = ".pdf"

// pdfMargin is the page margin in inches used when printing an article to PDF.
const pdfMargin = 0.4

// DownloadCommentsMode values for PrintArticlePageToPDF
const (
	DownloadCommentsNone = iota
	DownloadCommentsFirstPage
	DownloadCommentsAll
)

type V4CommentListResponse struct {
	Code int `json:"code"`
	Data struct {
		Page struct {
			More  bool `json:"more"`
			Count int  `json:"count"`
		} `json:"page"`
	} `json:"data"`
	Error struct{} `json:"error"`
	Extra struct {
		Cost      float64 `json:"cost"`
		RequestID string  `json:"request-id"`
	} `json:"extra"`
}

// PrintArticlePageToPDF use chromedp to print article page and save
func PrintArticlePageToPDF(parentCtx context.Context,
	article geektime.Article,
	dir string,
	cookies []*http.Cookie,
	cfg *config.AppConfig,
) error {
	rateLimit := false
	aid := article.AID

	pdfFileName := filepath.Join(dir, filenamify.Filenamify(article.Title)+PDFExtension)

	chromeCtx, chromeCancel := chromedp.NewContext(parentCtx)
	defer chromeCancel()

	timeoutCtx, timeoutCancel := context.WithTimeout(chromeCtx, time.Duration(cfg.PrintPDFTimeoutSeconds)*time.Second)
	defer timeoutCancel()

	var commentsDone uint32 = 0

	listenerCtx, listenerCtxCancel := context.WithCancel(timeoutCtx)
	defer listenerCtxCancel()

	listener := func(ev interface{}) {
		switch responseReceivedEvent := ev.(type) {
		case *network.EventResponseReceived:
			response := responseReceivedEvent.Response
			// rate limit detection
			if response.URL == geektime.DefaultBaseURL+"/serv/v1/article" && response.Status == 451 {
				logger.Warnf("Hit GeekTime rate limit when downloading article pdf, articleID: %d, pdfFileName: %s", aid, pdfFileName)
				rateLimit = true
				timeoutCancel()
				listenerCtxCancel()
				return
			}

			// if downloadComments is DownloadCommentsAll, monitor comment list responses
			if cfg.DownloadComments == DownloadCommentsAll {
				if strings.Contains(strings.ToLower(response.URL), "comment/list") {
					reqID := responseReceivedEvent.RequestID
					url := response.URL

					fetchAndHandleCommentList(listenerCtx, reqID, url, &commentsDone)
				}
			}
		}
	}
	if err := chromedp.Listen(listenerCtx, listener); err != nil {
		logger.Errorf(err, "Failed to listen to chromedp events")
		return err
	}

	deviceInfo := device.Info{
		Name:      "Custom Device",
		UserAgent: "Mozilla/5.0 (iPad; U; CPU OS 3_2 like Mac OS X; en-us) AppleWebKit/531.21.10 (KHTML, like Gecko) Version/4.0.4 Mobile/7B334b Safari/531.21.10",
		Width:     834,
		Height:    1194,
		Scale:     2,
		Landscape: false,
		Mobile:    true,
		Touch:     true,
	}

	tasks := []chromedp.Action[chromedp.Void]{
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			_, err := cdp.Call(ctx, t, network.Enable, network.EnableParams{})
			return err
		}),
		chromedp.Emulate(deviceInfo),
		setCookies(cookies),
		chromedp.Navigate(geektime.DefaultBaseURL + `/column/article/` + strconv.Itoa(aid)),
		chromedp.Sleep(time.Duration(cfg.PrintPDFWaitSeconds) * time.Second),
	}

	switch cfg.DownloadComments {
	case DownloadCommentsAll:
		tasks = append(tasks, touchScrollAction(&commentsDone))
	case DownloadCommentsNone:
		tasks = append(tasks, hideCommentsBlock())
	}

	tasks = append(tasks, hideRedundantElements(), printToPDF(pdfFileName))

	logger.Infof("Begin download article pdf, articleID: %d, pdfFileName: %s", aid, pdfFileName)

	err := chromedp.Do(timeoutCtx, tasks...)
	if err != nil {
		if rateLimit {
			logger.Warnf("Hit GeekTime rate limit when downloading article pdf, articleID: %d, pdfFileName: %s", aid, pdfFileName)
			return geektime.ErrGeekTimeRateLimit
		}
		logger.Errorf(err, "Failed to download article pdf")
		return err
	}

	return nil
}

func setCookies(cookies []*http.Cookie) chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		expr := cdp.TimeSinceEpoch(float64(time.Now().Add(180 * 24 * time.Hour).Unix()))

		for _, c := range cookies {
			_, err := cdp.Call(ctx, t, network.SetCookie, network.SetCookieParams{
				Name:     c.Name,
				Value:    c.Value,
				Expires:  expr,
				Domain:   geektime.GeekBangCookieDomain,
				HTTPOnly: &c.HttpOnly,
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func hideRedundantElements() chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		s := `
			// 隐藏header导航栏
			var header = document.querySelector('geek-header-mobile');
   			if(header){
      			header.style.display="none";
			}
			// 隐藏播放“讲述”音频栏	
			var audioPlayer = document.querySelector('div[class^="ColumnArticleMiniAudioPlayer"]');
			if(audioPlayer){
				audioPlayer.style.display="none"
			}
			// 隐藏“领资料”小按钮
			var leadsWrapper = document.querySelector('div[class^="leads-wrapper"]');
			if(leadsWrapper){
				leadsWrapper.style.display="none";
			}
			// 隐藏顶部“课程介绍”ICON
			var gotoColumn = document.querySelector('div[class^="Index_articleColumn"]');
			if(gotoColumn){
				gotoColumn.style.display="none"
			}
			// 隐藏收藏星星ICON
			var favBtn = document.querySelector('div[class*="Index_favBtn"]');
			if(favBtn){
				favBtn.style.display="none"
			}
			// 隐藏文末“分享给需要的人”模块
			var likeModule = document.querySelector('div[class^="ArticleLikeModuleMobile"]');
			if(likeModule){
				likeModule.style.display="none"
			}
			// 隐藏文末“上一篇，下一篇”跳转按钮
			var switchBtns = document.querySelector('div[class^="Index_switchBtns"]');
			if(switchBtns){
				switchBtns.style.display="none"
			}
			// 隐藏“写留言”按钮	
			var writeComment = document.querySelector('div[class*="Index_writeComment"]');
			if(writeComment){
				writeComment.style.display="none"
			}
			// 如果留言有“展开”按钮，则点击展开	
			var moreBtns = document.querySelectorAll('div[class^=CommentItem_more]');
			for (let btn of moreBtns) {
				btn.click();
			}
		`

		res, err := cdp.Call(ctx, t, runtime.Evaluate, runtime.EvaluateParams{Expression: s})
		if err != nil {
			return err
		}

		if res.ExceptionDetails != nil {
			return &chromedp.ExceptionError{ExceptionDetails: res.ExceptionDetails}
		}

		return nil
	})
}

func hideCommentsBlock() chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		hideCommentsExpression := `
			var comments = document.querySelector('div[class^="Index_articleComments"]')
			if(comments){
				comments.style.display="none"
			}
		`
		res, err := cdp.Call(ctx, t, runtime.Evaluate, runtime.EvaluateParams{Expression: hideCommentsExpression})
		if err != nil {
			return err
		}

		if res.ExceptionDetails != nil {
			return &chromedp.ExceptionError{ExceptionDetails: res.ExceptionDetails}
		}

		return nil
	})
}

func printToPDF(fileName string) chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		// PDFStream makes the browser return the PDF as a stream that chromedp
		// reads in pieces instead of one huge base64 message, which is what made
		// large pages time out before.
		data, err := chromedp.PrintToPDF(
			chromedp.PDFMargin(pdfMargin),
			chromedp.PDFStream(),
		)(ctx, t)
		if err != nil {
			return err
		}

		// open file truncating any existing content so we always write from start
		if err := os.WriteFile(fileName, data, 0o644); err != nil {
			return err
		}

		logger.Infof("Finish download article pdf, pdfFileName: %s", fileName)

		return nil
	})
}

// touchScrollAction returns a chromedp.Action that performs repeated touch
// scroll gestures until commentsDone is set or the action context is canceled.
func touchScrollAction(commentsDone *uint32) chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		for {
			if atomic.LoadUint32(commentsDone) == 1 {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}

			logger.Infof("Performing touch scroll to load more comments")

			_, _ = cdp.Call(ctx, t, input.DispatchTouchEvent, input.DispatchTouchEventParams{
				Type:        input.DispatchTouchEventTypeTouchStart,
				TouchPoints: []*input.TouchPoint{{X: 300, Y: 800}},
			})

			_, _ = cdp.Call(ctx, t, input.DispatchTouchEvent, input.DispatchTouchEventParams{
				Type:        input.DispatchTouchEventTypeTouchMove,
				TouchPoints: []*input.TouchPoint{{X: 300, Y: 400}},
			})

			_, _ = cdp.Call(ctx, t, input.DispatchTouchEvent, input.DispatchTouchEventParams{
				Type:        input.DispatchTouchEventTypeTouchEnd,
				TouchPoints: []*input.TouchPoint{},
			})

			time.Sleep(500 * time.Millisecond)
		}
	})
}

// fetchAndHandleCommentList fetches the response body for a comment list request
// and updates commentsDone when there are no more pages. It runs its work in a
// separate goroutine so callers can call it without blocking the Listen
// callback.
func fetchAndHandleCommentList(ctx context.Context, reqID network.RequestID, url string, commentsDone *uint32) {
	go func() {
		logger.Infof("Begin fetching comment list: %s", url)

		res, err := chromedp.Call(ctx, network.GetResponseBody, network.GetResponseBodyParams{RequestID: reqID})
		if err != nil {
			logger.Errorf(err, "Failed to get comment response body")
			return
		}

		var commentResp V4CommentListResponse
		if err := json.Unmarshal(res.Body, &commentResp); err != nil {
			logger.Errorf(err, "Failed to unmarshal comment response body")
			return
		}

		if commentResp.Code == 0 {
			logger.Infof("Article hasMoreComments=%v", commentResp.Data.Page.More)
			if !commentResp.Data.Page.More {
				logger.Infof("All comments have been loaded, preparing to generate PDF")
				atomic.StoreUint32(commentsDone, 1)
			}
		} else {
			logger.Errorf(nil, "Failed to fetch comment list, response code: %d", commentResp.Code)
		}
	}()
}
