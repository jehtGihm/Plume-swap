package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/joho/godotenv"
)

// Constants
const maxRetries = 3
const retryDelay = 5 * time.Second
const erc20ABI = `[{"constant":true,"inputs":[{"name":"_owner","type":"address"},{"name":"_spender","type":"address"}],"name":"allowance","outputs":[{"name":"","type":"uint256"}],"type":"function"},{"constant":false,"inputs":[{"name":"_spender","type":"address"},{"name":"_value","type":"uint256"}],"name":"approve","outputs":[{"name":"","type":"bool"}],"type":"function"},{"constant":true,"inputs":[{"name":"_owner","type":"address"}],"name":"balanceOf","outputs":[{"name":"balance","type":"uint256"}],"type":"function"}]`

// Structs for Enso API
type EnsoRouteRequest struct {
	FromAddress string `json:"fromAddress"`
	Receiver    string `json:"receiver"`
	ChainId     int    `json:"chainId"`
	AmountIn    string `json:"amountIn"`
	Slippage    string `json:"slippage"`
	TokenIn     string `json:"tokenIn"`
	TokenOut    string `json:"tokenOut"`
}
type EnsoTransaction struct {
	To    string `json:"to"`
	From  string `json:"from"`
	Data  string `json:"data"`
	Value string `json:"value"`
}
type EnsoRouteResponse struct {
	Tx EnsoTransaction `json:"tx"`
}

func main() {
	// 1. LOAD CONFIGURATION
	godotenv.Load()
	rpcURL := os.Getenv("RPC_URL")
	privateKeyHex := os.Getenv("PRIVATE_KEY")
	apiKey := os.Getenv("ENSO_API_KEY")
	plumeNativeAddress := os.Getenv("PLUME_NATIVE_ADDRESS")
	pusdAddress := os.Getenv("PUSD_ADDRESS")

	// >> NEW: Load the new strategy variables from .env
	sellPlumeAboveStr := os.Getenv("SELL_PLUME_ABOVE")
	buyPlumeBelowStr := os.Getenv("BUY_PLUME_BELOW")
	plumeSwapAmountStr := os.Getenv("PLUME_SWAP_AMOUNT")
	pusdSwapAmountStr := os.Getenv("PUSD_TO_PLUME_SWAP_AMOUNT")

	sellPlumeAboveWei := toWei(sellPlumeAboveStr, 18)
	buyPlumeBelowWei := toWei(buyPlumeBelowStr, 18)
	plumeSwapAmountWei := toWei(plumeSwapAmountStr, 18)
	pusdSwapAmountWei := toWei(pusdSwapAmountStr, 6)

	// 2. CONNECT AND SETUP
	client, err := ethclient.Dial(rpcURL)
	if err != nil {
		log.Fatalf("Failed to connect to Plume RPC: %v", err)
	}
	privateKey, err := crypto.HexToECDSA(privateKeyHex)
	if err != nil {
		log.Fatalf("Failed to parse private key: %v", err)
	}
	walletAddress := crypto.PubkeyToAddress(privateKey.PublicKey)
	chainID, err := client.ChainID(context.Background())
	if err != nil {
		log.Fatalf("Failed to get chain ID: %v", err)
	}
	log.Printf("🤖 Bot wallet address: %s | Chain ID: %s", walletAddress.Hex(), chainID)

	// 3. TRADING LOOP
	log.Println("🚀 Continuous swap bot started. Waiting for next cycle...")
	ticker := time.NewTicker(2 * time.Minute)
	defer ticker.Stop()

	for range ticker.C {
		log.Println("--- New trading cycle ---")
		plumeBalance, _ := getNativeBalance(client, walletAddress)
		pusdBalance, _ := getErc20Balance(client, common.HexToAddress(pusdAddress), walletAddress)
		if plumeBalance == nil || pusdBalance == nil {
			log.Println("Could not retrieve balances. Skipping.")
			continue
		}
		log.Printf("Balances | PLUME: %s | pUSD: %s", formatAsDecimal(plumeBalance, 18), formatAsDecimal(pusdBalance, 6))

		// >> NEW: Simplified logic without a neutral zone
		if plumeBalance.Cmp(sellPlumeAboveWei) > 0 {
			// SWAP PLUME -> pUSD
			log.Printf("PLUME balance is above %s. Swapping %s PLUME for pUSD...", sellPlumeAboveStr, plumeSwapAmountStr)
			txRoute, err := getSwapRoute(apiKey, walletAddress.Hex(), plumeNativeAddress, pusdAddress, plumeSwapAmountWei.String(), "50")
			if err != nil {
				log.Printf("Error getting PLUME->pUSD route: %v", err)
				continue
			}
			executeSwap(client, privateKey, chainID, txRoute)

		} else if plumeBalance.Cmp(buyPlumeBelowWei) < 0 && pusdBalance.Cmp(pusdSwapAmountWei) >= 0 {
			// SWAP pUSD -> PLUME
			log.Printf("PLUME balance is below %s. Swapping %s pUSD for PLUME...", buyPlumeBelowStr, pusdSwapAmountStr)
			txRoute, err := getSwapRoute(apiKey, walletAddress.Hex(), pusdAddress, plumeNativeAddress, pusdSwapAmountWei.String(), "50")
			if err != nil {
				log.Printf("Error getting pUSD->PLUME route: %v", err)
				continue
			}

			err = checkAndApproveErc20(client, privateKey, chainID, common.HexToAddress(pusdAddress), common.HexToAddress(txRoute.To), pusdSwapAmountWei)
			if err != nil {
				log.Printf("Error in approval check: %v", err)
				continue
			}

			executeSwap(client, privateKey, chainID, txRoute)
		} else {
			log.Println("Balance is exactly at the threshold. No action taken.")
		}
	}
}

// #############################################################################
// ## HELPER FUNCTIONS (UPGRADED)
// #############################################################################

// getSwapRoute now includes a retry mechanism
func getSwapRoute(apiKey, fromAddress, tokenIn, tokenOut, amountIn, slippage string) (*EnsoTransaction, error) {
	var lastErr error
	for attempt := 1; attempt <= maxRetries; attempt++ {
		tx, err := tryGetSwapRoute(apiKey, fromAddress, tokenIn, tokenOut, amountIn, slippage)
		if err == nil {
			return tx, nil
		}
		lastErr = err
		log.Printf("Attempt %d to get swap route failed: %v. Retrying in %s...", attempt, err, retryDelay)
		time.Sleep(retryDelay)
	}
	return nil, fmt.Errorf("failed to get swap route after %d attempts: %w", maxRetries, lastErr)
}

func tryGetSwapRoute(apiKey, fromAddress, tokenIn, tokenOut, amountIn, slippage string) (*EnsoTransaction, error) {
	apiURL := "https://api.enso.finance/api/v1/shortcuts/route"
	reqBody := EnsoRouteRequest{FromAddress: fromAddress, Receiver: fromAddress, ChainId: 98866, AmountIn: amountIn, Slippage: slippage, TokenIn: tokenIn, TokenOut: tokenOut}
	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("POST", apiURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("enso API error: %s, body: %s", resp.Status, string(bodyBytes))
	}
	var r EnsoRouteResponse
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, err
	}
	return &r.Tx, nil
}

// executeSwap now includes dynamic gas estimation
func executeSwap(client *ethclient.Client, pk *ecdsa.PrivateKey, chainID *big.Int, tx *EnsoTransaction) {
	fromAddress := crypto.PubkeyToAddress(pk.PublicKey)
	nonce, err := client.PendingNonceAt(context.Background(), fromAddress)
	if err != nil {
		log.Printf("Nonce err: %v", err)
		return
	}
	gasPrice, err := client.SuggestGasPrice(context.Background())
	if err != nil {
		log.Printf("Gas price err: %v", err)
		return
	}

	toAddress := common.HexToAddress(tx.To)
	data := common.FromHex(tx.Data)
	value := new(big.Int)
	value.SetString(tx.Value, 10)

	// >> DYNAMIC GAS ESTIMATION
	msg := ethereum.CallMsg{From: fromAddress, To: &toAddress, GasPrice: gasPrice, Value: value, Data: data}
	gasLimit, err := client.EstimateGas(context.Background(), msg)
	if err != nil {
		log.Printf("Gas estimation err: %v. Using default.", err)
		gasLimit = 1000000
	}
	gasLimit = gasLimit * 120 / 100 // Add 20% buffer

	txData := &types.LegacyTx{Nonce: nonce, GasPrice: gasPrice, Gas: gasLimit, To: &toAddress, Value: value, Data: data}
	signedTx, err := types.SignTx(types.NewTx(txData), types.NewEIP155Signer(chainID), pk)
	if err != nil {
		log.Printf("Sign err: %v", err)
		return
	}
	err = client.SendTransaction(context.Background(), signedTx)
	if err != nil {
		log.Printf("Send err: %v", err)
		return
	}
	log.Printf("✅ Swap transaction sent! Hash: %s", signedTx.Hash().Hex())
}

// checkAndApproveErc20 handles token approvals
func checkAndApproveErc20(client *ethclient.Client, pk *ecdsa.PrivateKey, chainID *big.Int, token, spender common.Address, amount *big.Int) error {
	parsedABI, _ := abi.JSON(strings.NewReader(erc20ABI))
	fromAddress := crypto.PubkeyToAddress(pk.PublicKey)

	// Check current allowance
	allowanceData, _ := parsedABI.Pack("allowance", fromAddress, spender)
	res, err := client.CallContract(context.Background(), ethereum.CallMsg{To: &token, Data: allowanceData}, nil)
	if err != nil {
		return fmt.Errorf("failed to check allowance: %w", err)
	}
	allowance := new(big.Int).SetBytes(res)

	if allowance.Cmp(amount) >= 0 {
		log.Printf("Sufficient pUSD allowance already exists for router.")
		return nil
	}

	log.Printf("pUSD allowance is too low. Sending approval transaction for maximum amount...")

	// Approve for max amount to avoid future approvals
	maxAmount := new(big.Int)
	maxAmount.SetString("ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", 16)
	approveData, _ := parsedABI.Pack("approve", spender, maxAmount)

	// Send the approval transaction (similar logic to executeSwap)
	nonce, _ := client.PendingNonceAt(context.Background(), fromAddress)
	gasPrice, _ := client.SuggestGasPrice(context.Background())
	msg := ethereum.CallMsg{From: fromAddress, To: &token, Data: approveData}
	gasLimit, err := client.EstimateGas(context.Background(), msg)
	if err != nil {
		return fmt.Errorf("failed to estimate gas for approval: %w", err)
	}

	txData := &types.LegacyTx{Nonce: nonce, GasPrice: gasPrice, Gas: gasLimit * 120 / 100, To: &token, Data: approveData}
	signedTx, err := types.SignTx(types.NewTx(txData), types.NewEIP155Signer(chainID), pk)
	if err != nil {
		return fmt.Errorf("failed to sign approval: %w", err)
	}
	err = client.SendTransaction(context.Background(), signedTx)
	if err != nil {
		return fmt.Errorf("failed to send approval: %w", err)
	}

	log.Printf("Sent approval transaction: %s. Waiting for it to be mined...", signedTx.Hash().Hex())
	// In a true production system, you would wait for the receipt here. For this bot, we'll proceed
	// and assume it will be mined before the next cycle or the subsequent swap.
	time.Sleep(30 * time.Second) // Wait 30s for the approval to likely confirm

	return nil
}

// Balance and formatting helpers
func getNativeBalance(c *ethclient.Client, a common.Address) (*big.Int, error) {
	return c.BalanceAt(context.Background(), a, nil)
}
func getErc20Balance(c *ethclient.Client, t, w common.Address) (*big.Int, error) {
	p, _ := abi.JSON(strings.NewReader(erc20ABI))
	d, _ := p.Pack("balanceOf", w)
	r, err := c.CallContract(context.Background(), ethereum.CallMsg{To: &t, Data: d}, nil)
	if err != nil {
		return nil, err
	}
	b := new(big.Int).SetBytes(r)
	return b, nil
}

// toWei converts a string amount (e.g., "2.5") to a big.Int in wei
func toWei(amount string, decimals int) *big.Int {
	// Create a new big.Float from the string amount
	fAmount, _ := new(big.Float).SetString(amount)

	// >> FIX: Check if the conversion was successful. If not, fAmount will be nil.
	if fAmount == nil {
		log.Printf("Warning: could not parse value '%s' from .env file. Defaulting to 0.", amount)
		return big.NewInt(0)
	}

	// Proceed with the rest of the conversion
	iMultiplier := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	fMultiplier := new(big.Float).SetInt(iMultiplier)

	result := new(big.Float).Mul(fAmount, fMultiplier)
	iResult, _ := result.Int(nil)
	return iResult
}
func formatAsDecimal(wei *big.Int, decimals int) string {
	if wei == nil {
		return "0.0000"
	}
	fBalance := new(big.Float).SetInt(wei)
	fPower := new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil))
	result := new(big.Float).Quo(fBalance, fPower)
	return result.Text('f', 4)
}
