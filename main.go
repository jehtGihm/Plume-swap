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
	sellPlumeAboveStr := os.Getenv("SELL_PLUME_ABOVE")
	buyPlumeBelowStr := os.Getenv("BUY_PLUME_BELOW")
	plumeSwapAmountStr := os.Getenv("PLUME_SWAP_AMOUNT")
	pusdSwapAmountStr := os.Getenv("PUSD_TO_PLUME_SWAP_AMOUNT")
	maxFeeStr := os.Getenv("MAX_NETWORK_FEE_PLUME")

	sellPlumeAboveWei := toWei(sellPlumeAboveStr, 18)
	buyPlumeBelowWei := toWei(buyPlumeBelowStr, 18)
	plumeSwapAmountWei := toWei(plumeSwapAmountStr, 18)
	pusdSwapAmountWei := toWei(pusdSwapAmountStr, 6)
	maxFeeWei := toWei(maxFeeStr, 18)

	// 2. CONNECT AND SETUP
	client, err := ethclient.Dial(rpcURL)
	if err != nil {
		log.Fatalf("Failed to connect: %v", err)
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
	log.Println("🚀 EIP-1559 bot started. Waiting for next cycle...")
	ticker := time.NewTicker(30 * time.Second)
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

		if plumeBalance.Cmp(sellPlumeAboveWei) > 0 {
			log.Printf("PLUME balance is above %s. Checking fee to swap %s PLUME...", sellPlumeAboveStr, plumeSwapAmountStr)
			handleSwap(client, privateKey, chainID, apiKey, walletAddress, plumeNativeAddress, pusdAddress, plumeSwapAmountWei, maxFeeWei)
		} else if plumeBalance.Cmp(buyPlumeBelowWei) < 0 && pusdBalance.Cmp(pusdSwapAmountWei) >= 0 {
			log.Printf("PLUME balance is below %s. Checking fee to swap %s pUSD...", buyPlumeBelowStr, pusdSwapAmountStr)
			handleSwap(client, privateKey, chainID, apiKey, walletAddress, pusdAddress, plumeNativeAddress, pusdSwapAmountWei, maxFeeWei)
		} else {
			log.Println("Balances are within desired range. No action taken.")
		}
	}
}

// #############################################################################
// ## HELPER FUNCTIONS (UPGRADED)
// #############################################################################

func handleSwap(client *ethclient.Client, pk *ecdsa.PrivateKey, chainID *big.Int, apiKey string, walletAddress common.Address, tokenIn, tokenOut string, amountIn, maxFeeWei *big.Int) {
	txRoute, err := getSwapRoute(apiKey, walletAddress.Hex(), tokenIn, tokenOut, amountIn.String(), "50")
	if err != nil {
		log.Printf("Error getting route: %v", err)
		return
	}

	estimatedFee, err := estimateTransactionFee(client, walletAddress, txRoute)
	if err != nil {
		log.Printf("Could not estimate fee: %v", err)
		return
	}
	log.Printf("Estimated network fee: %s PLUME", formatAsDecimal(estimatedFee, 18))

	if estimatedFee.Cmp(maxFeeWei) > 0 {
		log.Printf("Fee is too high (%s PLUME). Skipping swap.", formatAsDecimal(estimatedFee, 18))
		return
	}

	isNativeOut := tokenOut == os.Getenv("PLUME_NATIVE_ADDRESS")
	if !isNativeOut { // If we are swapping an ERC20 token out
		err = checkAndApproveErc20(client, pk, chainID, common.HexToAddress(tokenIn), common.HexToAddress(txRoute.To), amountIn)
		if err != nil {
			log.Printf("Error in approval check: %v", err)
			return
		}
	}

	executeSwap(client, pk, chainID, txRoute)
}

func estimateTransactionFee(client *ethclient.Client, from common.Address, tx *EnsoTransaction) (*big.Int, error) {
	toAddress := common.HexToAddress(tx.To)
	data := common.FromHex(tx.Data)
	value := new(big.Int)
	value.SetString(tx.Value, 10)

	// >> EIP-1559 Fee Estimation
	gasTipCap, err := client.SuggestGasTipCap(context.Background())
	if err != nil {
		return nil, err
	}

	latestBlock, err := client.HeaderByNumber(context.Background(), nil)
	if err != nil {
		return nil, err
	}
	baseFee := latestBlock.BaseFee
	gasFeeCap := new(big.Int).Add(gasTipCap, baseFee)

	msg := ethereum.CallMsg{From: from, To: &toAddress, GasTipCap: gasTipCap, GasFeeCap: gasFeeCap, Value: value, Data: data}
	gasLimit, err := client.EstimateGas(context.Background(), msg)
	if err != nil {
		return nil, err
	}

	gasLimit = gasLimit * 120 / 100 // 20% buffer

	// The estimated fee is the gas limit multiplied by the total possible fee per gas (base + tip)
	fee := new(big.Int).Mul(gasFeeCap, new(big.Int).SetUint64(gasLimit))
	return fee, nil
}

func executeSwap(client *ethclient.Client, pk *ecdsa.PrivateKey, chainID *big.Int, tx *EnsoTransaction) {
	fromAddress := crypto.PubkeyToAddress(pk.PublicKey)
	nonce, err := client.PendingNonceAt(context.Background(), fromAddress)
	if err != nil {
		log.Printf("Nonce err: %v", err)
		return
	}

	// >> EIP-1559 UPGRADE
	gasTipCap, err := client.SuggestGasTipCap(context.Background())
	if err != nil {
		log.Printf("Gas tip err: %v", err)
		return
	}

	latestBlock, err := client.HeaderByNumber(context.Background(), nil)
	if err != nil {
		log.Printf("Header err: %v", err)
		return
	}
	baseFee := latestBlock.BaseFee
	gasFeeCap := new(big.Int).Add(gasTipCap, baseFee)

	toAddress := common.HexToAddress(tx.To)
	data := common.FromHex(tx.Data)
	value := new(big.Int)
	value.SetString(tx.Value, 10)

	msg := ethereum.CallMsg{From: fromAddress, To: &toAddress, GasTipCap: gasTipCap, GasFeeCap: gasFeeCap, Value: value, Data: data}
	gasLimit, err := client.EstimateGas(context.Background(), msg)
	if err != nil {
		log.Printf("Gas estimation err: %v. Using default.", err)
		gasLimit = 1000000
	}
	gasLimit = gasLimit * 120 / 100

	// >> EIP-1559 UPGRADE: Create a DynamicFeeTx
	txData := &types.DynamicFeeTx{
		ChainID:   chainID,
		Nonce:     nonce,
		GasTipCap: gasTipCap,
		GasFeeCap: gasFeeCap,
		Gas:       gasLimit,
		To:        &toAddress,
		Value:     value,
		Data:      data,
	}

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

func checkAndApproveErc20(client *ethclient.Client, pk *ecdsa.PrivateKey, chainID *big.Int, token, spender common.Address, amount *big.Int) error {
	parsedABI, _ := abi.JSON(strings.NewReader(erc20ABI))
	fromAddress := crypto.PubkeyToAddress(pk.PublicKey)
	allowanceData, _ := parsedABI.Pack("allowance", fromAddress, spender)
	res, err := client.CallContract(context.Background(), ethereum.CallMsg{To: &token, Data: allowanceData}, nil)
	if err != nil {
		return fmt.Errorf("failed to check allowance: %w", err)
	}
	allowance := new(big.Int).SetBytes(res)
	if allowance.Cmp(amount) >= 0 {
		return nil
	}

	log.Printf("Token allowance is too low. Sending approval transaction...")
	maxAmount := new(big.Int)
	maxAmount.SetString("ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", 16)
	approveData, _ := parsedABI.Pack("approve", spender, maxAmount)

	// >> EIP-1559 UPGRADE for approval transaction
	nonce, _ := client.PendingNonceAt(context.Background(), fromAddress)
	gasTipCap, _ := client.SuggestGasTipCap(context.Background())
	latestBlock, _ := client.HeaderByNumber(context.Background(), nil)
	baseFee := latestBlock.BaseFee
	gasFeeCap := new(big.Int).Add(gasTipCap, baseFee)
	msg := ethereum.CallMsg{From: fromAddress, To: &token, Data: approveData}
	gasLimit, err := client.EstimateGas(context.Background(), msg)
	if err != nil {
		return fmt.Errorf("failed to estimate gas for approval: %w", err)
	}

	txData := &types.DynamicFeeTx{ChainID: chainID, Nonce: nonce, GasTipCap: gasTipCap, GasFeeCap: gasFeeCap, Gas: gasLimit * 120 / 100, To: &token, Data: approveData}
	signedTx, err := types.SignTx(types.NewTx(txData), types.NewEIP155Signer(chainID), pk)
	if err != nil {
		return fmt.Errorf("failed to sign approval: %w", err)
	}
	err = client.SendTransaction(context.Background(), signedTx)
	if err != nil {
		return fmt.Errorf("failed to send approval: %w", err)
	}
	log.Printf("Sent approval transaction: %s. Waiting for it to be mined...", signedTx.Hash().Hex())
	time.Sleep(30 * time.Second)
	return nil
}

// Other helpers (getSwapRoute, balances, etc.) remain largely the same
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
func toWei(amount string, decimals int) *big.Int {
	fAmount, _ := new(big.Float).SetString(amount)
	if fAmount == nil {
		log.Printf("Warning: could not parse value '%s' from .env file. Defaulting to 0.", amount)
		return big.NewInt(0)
	}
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
